package events

import (
	"sync"
	"time"
)

// The extended-regime cooldown ladder. Windows run 5, 10, 20, 40, then 60 minutes, stepping once
// per failed probe and clamped at the 1 hour ceiling. They are deliberately not floored at the
// flush interval.
const (
	cooldownInitialDelay   = 5 * time.Minute
	cooldownMaxDelay       = time.Hour
	cooldownResetThreshold = 2
)

// windowToken identifies the era (the span between window boundaries) in which a delivery was
// dispatched. The zero value is never current, so an unstamped payload cannot pass for a live
// delivery.
type windowToken struct {
	generation int
}

// deliveryCooldownTracker decides when event delivery is in a cooldown window after an unexpected
// failure, so that a condition such as an invalid SDK key backs delivery off in bounded windows
// and recovers on its own instead of disabling delivery permanently. An outcome reported with a
// stale windowToken updates nothing, which confines ladder movement and the success streak to
// actual probes when deliveries overlap a window boundary.
//
// The tracker is pure state: it starts no timers and does no I/O or logging. It is NOT safe for
// concurrent use; a caller that dispatches deliveries from multiple goroutines must serialize
// access to it (see the publisher's mutex-guarded use).
type deliveryCooldownTracker struct {
	nowFn                func() time.Time
	attempts             int
	consecutiveSuccesses int
	windowEnd            time.Time
	epoch                int
}

func newDeliveryCooldownTracker(nowFn func() time.Time) *deliveryCooldownTracker {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &deliveryCooldownTracker{nowFn: nowFn}
}

// inCooldown reports whether a cooldown window is in effect.
func (c *deliveryCooldownTracker) inCooldown() bool {
	return !c.windowEnd.IsZero() && c.nowFn().Before(c.windowEnd)
}

// beginDelivery returns the token that a delivery dispatched now must present with its outcome.
func (c *deliveryCooldownTracker) beginDelivery() windowToken {
	return windowToken{generation: c.epoch + 1}
}

// isCurrent reports whether a delivery dispatched with this token is from the current era, that
// is, no window has opened or ended since the token was issued.
func (c *deliveryCooldownTracker) isCurrent(token windowToken) bool {
	return token.generation == c.epoch+1
}

// remaining reports how much of the current window is left, or zero outside a window.
func (c *deliveryCooldownTracker) remaining() time.Duration {
	if c.windowEnd.IsZero() {
		return 0
	}
	if r := c.windowEnd.Sub(c.nowFn()); r > 0 {
		return r
	}
	return 0
}

// recordSuccess records a successful delivery. The retry state resets only after
// cooldownResetThreshold consecutive successes. It returns true when this success is the first
// probe after a window ended.
func (c *deliveryCooldownTracker) recordSuccess(token windowToken) (resumed bool) {
	if !c.isCurrent(token) {
		return false
	}
	if c.inCooldown() { // defensive; a current token cannot originate inside a window
		return false
	}
	if !c.windowEnd.IsZero() {
		c.windowEnd = time.Time{}
		resumed = true
		// The probe ends the window: the tokens previously given out go stale.
		c.epoch++
	}
	c.consecutiveSuccesses++
	if c.consecutiveSuccesses >= cooldownResetThreshold {
		c.attempts = 0
	}
	return resumed
}

// recordFailure records a delivery failure that was not unexpected. It breaks the
// consecutive-success streak, even on a stale token, but never opens or lengthens a window.
func (c *deliveryCooldownTracker) recordFailure(token windowToken) {
	if token == (windowToken{}) {
		return // unstamped: not the outcome of a real delivery
	}
	// A real failure breaks the streak regardless of its era: the reset threshold counts
	// consecutive successful deliveries, and a failure between two successes makes them
	// non-consecutive no matter which round dispatched it.
	c.consecutiveSuccesses = 0
	if !c.isCurrent(token) {
		return
	}
	if c.inCooldown() { // defensive; a current token cannot originate inside a window
		return
	}
	if !c.windowEnd.IsZero() {
		// A probe that fails recoverably still ends the window: clear it so a later success is
		// not misreported as the resumption.
		c.windowEnd = time.Time{}
		c.epoch++
	}
}

// recordUnexpectedFailure records a delivery failure classified as unexpected, opening a cooldown
// window. A stale token still breaks the consecutive-success streak but never opens or steps a
// window. It returns the length of the window that was opened, and whether one was opened.
func (c *deliveryCooldownTracker) recordUnexpectedFailure(token windowToken) (time.Duration, bool) {
	if token == (windowToken{}) {
		return 0, false // unstamped: not the outcome of a real delivery
	}
	// See recordFailure: a real failure breaks the streak regardless of its era.
	c.consecutiveSuccesses = 0
	if !c.isCurrent(token) {
		return 0, false
	}
	if c.inCooldown() { // defensive; a current token cannot originate inside a window
		return 0, false
	}
	c.attempts++
	c.epoch++
	window := cooldownMaxDelay
	// Compare against the ceiling scaled down rather than the base scaled up, so the shift cannot
	// overflow. (A shift of 63 or more would always be clamped anyway.)
	exponent := c.attempts - 1
	if exponent >= 0 && exponent < 63 && cooldownInitialDelay <= cooldownMaxDelay>>exponent {
		window = cooldownInitialDelay << exponent
	}
	c.windowEnd = c.nowFn().Add(window)
	return window, true
}

// syncCooldown wraps deliveryCooldownTracker with a mutex so the publisher's dispatch goroutine
// (which decides per flush whether to deliver or discard) and its delivery goroutines (which
// report outcomes concurrently) can share one tracker safely. One instance exists per
// HTTPEventPublisher, matching Relay's per-publisher shutdown scope.
type syncCooldown struct {
	mu              sync.Mutex
	t               *deliveryCooldownTracker
	lastWarnedEpoch int
}

func newSyncCooldown(nowFn func() time.Time) *syncCooldown {
	return &syncCooldown{t: newDeliveryCooldownTracker(nowFn)}
}

// beginDeliveryUnlessInCooldown atomically reports whether delivery may proceed now. When ok is
// true the caller must dispatch the delivery and later report its outcome with the returned token;
// when ok is false a cooldown window is open and the batch must be discarded with no delivery
// attempt.
func (s *syncCooldown) beginDeliveryUnlessInCooldown() (token windowToken, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t.inCooldown() {
		return windowToken{}, false
	}
	return s.t.beginDelivery(), true
}

func (s *syncCooldown) recordSuccess(token windowToken) (resumed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.t.recordSuccess(token)
}

func (s *syncCooldown) recordFailure(token windowToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t.recordFailure(token)
}

func (s *syncCooldown) recordUnexpectedFailure(token windowToken) (window time.Duration, opened bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.t.recordUnexpectedFailure(token)
}

func (s *syncCooldown) remaining() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.t.remaining()
}

// takeDiscardWarning returns true at most once per cooldown window, so the first in-window discard
// can be logged at a higher level and the rest at debug.
func (s *syncCooldown) takeDiscardWarning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t.epoch != s.lastWarnedEpoch {
		s.lastWarnedEpoch = s.t.epoch
		return true
	}
	return false
}

// clear resets all cooldown state. It is used when the credential is replaced: the operator has
// supplied a new key, so there is no reason to keep backing off against the old one.
func (s *syncCooldown) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Advance the epoch (rather than resetting it) so a delivery that was already in flight when
	// the credential was replaced is treated as stale and cannot reopen a window after the clear.
	// Everything else about the backoff state is reset.
	s.t.epoch++
	s.t.windowEnd = time.Time{}
	s.t.attempts = 0
	s.t.consecutiveSuccesses = 0
	s.lastWarnedEpoch = 0
}
