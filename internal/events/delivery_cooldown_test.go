package events

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// failPastWindow records an unexpected failure on a fresh attempt and then advances the clock past
// the window it opened, returning the window length.
func failPastWindow(t *testing.T, c *fakeClock, tr *deliveryCooldownTracker) time.Duration {
	t.Helper()
	window, opened := tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.True(t, opened)
	assert.Greater(t, window, time.Duration(0))
	c.Advance(window + time.Second)
	return window
}

func TestCooldownStartsOutsideWindow(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	assert.False(t, tr.inCooldown())
	assert.Equal(t, time.Duration(0), tr.remaining())
}

func TestCooldownWindowDoublesToCeiling(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		got := failPastWindow(t, c, tr)
		assert.Equalf(t, w, got, "rung %d", i)
	}
}

func TestCooldownResetsAfterTwoConsecutiveSuccesses(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	failPastWindow(t, c, tr)
	tr.recordSuccess(tr.beginDelivery())
	tr.recordSuccess(tr.beginDelivery())
	// Retry state reset, so a new unexpected failure starts over at the initial delay.
	window, opened := tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.True(t, opened)
	assert.Equal(t, 5*time.Minute, window)
}

func TestCooldownSingleSuccessDoesNotReset(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	failPastWindow(t, c, tr)
	tr.recordSuccess(tr.beginDelivery())
	window, _ := tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.Equal(t, 10*time.Minute, window)
}

func TestCooldownOrdinaryFailureBreaksStreakWithoutWindow(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	tr.recordFailure(tr.beginDelivery())
	assert.False(t, tr.inCooldown())

	failPastWindow(t, c, tr)
	tr.recordSuccess(tr.beginDelivery())
	tr.recordFailure(tr.beginDelivery()) // the two successes around it are no longer consecutive
	tr.recordSuccess(tr.beginDelivery())
	window, _ := tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.Equal(t, 10*time.Minute, window)
}

func TestCooldownStaleOutcomeDoesNotMoveWindowOrLadder(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)

	preWindow := tr.beginDelivery()
	window, opened := tr.recordUnexpectedFailure(preWindow)
	assert.True(t, opened)
	assert.Equal(t, 5*time.Minute, window)

	// An outcome arriving while the window is open is from a delivery already in flight; its token
	// is stale, so it neither extends the window nor advances the ladder.
	c.Advance(time.Minute)
	_, opened = tr.recordUnexpectedFailure(preWindow)
	assert.False(t, opened)
	assert.Equal(t, 4*time.Minute, tr.remaining())

	// The next real failed probe doubles once, to 10 minutes, not twice.
	c.Advance(5 * time.Minute)
	window, _ = tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.Equal(t, 10*time.Minute, window)
}

func TestCooldownStaleFailureStillBreaksStreak(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	// Token issued before the window opens, so it will be stale once the window opens.
	inFlight := tr.beginDelivery()
	failPastWindow(t, c, tr)
	tr.recordSuccess(tr.beginDelivery()) // one credited success after the window
	// The stale ordinary failure must still break the streak.
	tr.recordFailure(inFlight)
	tr.recordSuccess(tr.beginDelivery())
	window, _ := tr.recordUnexpectedFailure(tr.beginDelivery())
	assert.Equal(t, 10*time.Minute, window, "stale failure should have prevented the reset")
}

func TestCooldownRemainingCountsDown(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	tr.recordUnexpectedFailure(tr.beginDelivery())
	c.Advance(2 * time.Minute)
	assert.Equal(t, 3*time.Minute, tr.remaining())
	assert.True(t, tr.inCooldown())
	c.Advance(3*time.Minute + time.Second)
	assert.Equal(t, time.Duration(0), tr.remaining())
	assert.False(t, tr.inCooldown())
}

func TestCooldownResumeReportedOnlyOnce(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	assert.False(t, tr.recordSuccess(tr.beginDelivery())) // no window ever opened
	tr.recordUnexpectedFailure(tr.beginDelivery())
	c.Advance(5*time.Minute + time.Second)
	assert.True(t, tr.recordSuccess(tr.beginDelivery()))  // the probe ends the window
	assert.False(t, tr.recordSuccess(tr.beginDelivery())) // only reported once
}

func TestCooldownDiscardWarningOncePerWindow(t *testing.T) {
	c := newFakeClock()
	tr := newDeliveryCooldownTracker(c.Now)
	tr.recordUnexpectedFailure(tr.beginDelivery())
	c.Advance(time.Minute)

	first, remaining := tr.takeDiscardWarning()
	assert.True(t, first, "the first discard in a window warns")
	assert.Equal(t, 4*time.Minute, remaining)
	first, _ = tr.takeDiscardWarning()
	assert.False(t, first, "later discards in the same window do not")

	c.Advance(4*time.Minute + time.Second)
	tr.recordUnexpectedFailure(tr.beginDelivery())
	first, remaining = tr.takeDiscardWarning()
	assert.True(t, first, "a new window warns again")
	assert.Equal(t, 10*time.Minute, remaining)
}

func TestSyncCooldownInCooldown(t *testing.T) {
	c := newFakeClock()
	s := newSyncCooldown(c.Now)
	assert.False(t, s.inCooldown())
	window, opened := s.recordUnexpectedFailure(s.beginDelivery())
	assert.True(t, opened)
	assert.Equal(t, 5*time.Minute, window)
	assert.True(t, s.inCooldown(), "a window is open after an unexpected failure")
	c.Advance(window + time.Second)
	assert.False(t, s.inCooldown(), "the window elapses")
}

func TestSyncCooldownClearResetsState(t *testing.T) {
	c := newFakeClock()
	s := newSyncCooldown(c.Now)
	s.recordUnexpectedFailure(s.beginDelivery())
	assert.True(t, s.inCooldown(), "should be in cooldown")
	s.clear()
	assert.False(t, s.inCooldown(), "clear should have ended the cooldown")
	// After clear the ladder restarts at the initial delay.
	window, _ := s.recordUnexpectedFailure(s.beginDelivery())
	assert.Equal(t, 5*time.Minute, window)
}

func TestSyncCooldownClearStalesInFlightDelivery(t *testing.T) {
	c := newFakeClock()
	s := newSyncCooldown(c.Now)
	// A delivery is dispatched against the old credential (no window open yet).
	inFlight := s.beginDelivery()
	// The credential is replaced before that delivery's outcome comes back.
	s.clear()
	// The straggler's unexpected failure is about the old credential and must not reopen a window
	// after the clear; its token is now stale.
	_, opened := s.recordUnexpectedFailure(inFlight)
	assert.False(t, opened, "a delivery in flight across clear() must not reopen a window")
	assert.False(t, s.inCooldown(), "no window should be open after clear")
}

// TestSyncCooldownConcurrentOutcomes exercises the mutex under concurrent record calls so the race
// detector can verify the wrapper serializes access to the non-concurrency-safe tracker.
func TestSyncCooldownConcurrentOutcomes(t *testing.T) {
	c := newFakeClock()
	s := newSyncCooldown(c.Now)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.inCooldown() {
				_, _ = s.takeDiscardWarning()
				return
			}
			token := s.beginDelivery()
			s.recordUnexpectedFailure(token)
			s.recordFailure(token)
			s.recordSuccess(token)
		}()
	}
	wg.Wait()
}
