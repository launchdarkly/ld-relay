package events

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/logging/logtest"

	ldevents "github.com/launchdarkly/go-sdk-events/v3"
	"github.com/launchdarkly/go-test-helpers/v3/httphelpers"

	"github.com/stretchr/testify/assert"
)

// The cooldown's ladder, reset threshold, and window timing are covered in detail by go-sdk-events'
// tests of DeliveryCooldownTracker. These tests cover how the publisher uses the tracker: which
// outcomes reach it, what a flush does in a window, one token per flush, resetting on rotation, and,
// with a fake clock, a window expiring and the backoff stepping after a failed probe.

// fakeCooldownClock is a clock for a DeliveryCooldownTracker that moves only when a test advances it.
type fakeCooldownClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeCooldownClock() *fakeCooldownClock {
	return &fakeCooldownClock{now: time.Unix(1_000_000, 0)}
}

func (c *fakeCooldownClock) nowFn() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeCooldownClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// windowRemaining reports how much of the tracker's current window is left. It reads this through
// TakeDiscardWarning, so it also uses up the window's one discard warning: the window's next
// discard then logs at debug, not warn.
func windowRemaining(tracker deliveryCooldown) time.Duration {
	_, remaining := tracker.TakeDiscardWarning()
	return remaining
}

// countingFlipHandler is an events endpoint whose status code can be flipped mid-test, and which
// counts the delivery attempts it actually received.
type countingFlipHandler struct {
	mu     sync.Mutex
	status int
	hits   int
}

func (h *countingFlipHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	h.hits++
	s := h.status
	h.mu.Unlock()
	w.WriteHeader(s)
}

func (h *countingFlipHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hits
}

func (h *countingFlipHandler) setStatus(s int) {
	h.mu.Lock()
	h.status = s
	h.mu.Unlock()
}

// testEventMetrics is an events.EventMetrics that counts outcomes, distinguishing real failed sends
// (with their status code) from in-cooldown discards.
type testEventMetrics struct {
	mu           sync.Mutex
	sent         int
	failed       int
	failedStatus []int
	discarded    int
}

func (m *testEventMetrics) RecordDroppedEvents(int)   {}
func (m *testEventMetrics) RecordEventsBytesSent(int) {}
func (m *testEventMetrics) RecordPendingEvents(int)   {}

func (m *testEventMetrics) RecordEventsSent(count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent += count
}

func (m *testEventMetrics) RecordEventsFailedSend(count int, metadata EventSendFailureMetadata) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if metadata.DiscardedInCooldown {
		m.discarded += count
		return
	}
	m.failed += count
	m.failedStatus = append(m.failedStatus, metadata.StatusCode)
}

func (m *testEventMetrics) counts() (sent, failed, discarded int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent, m.failed, m.discarded
}

func (m *testEventMetrics) lastFailedStatus() (int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.failedStatus) == 0 {
		return 0, false
	}
	return m.failedStatus[len(m.failedStatus)-1], true
}

// recordingCooldown is a real cooldown tracker that also records each delivery outcome the
// publisher reports to it, with the token it was reported under.
type recordingCooldown struct {
	*ldevents.DeliveryCooldownTracker
	mu       sync.Mutex
	issued   []ldevents.WindowToken
	outcomes []recordedOutcome
}

type recordedOutcome struct {
	kind  string
	token ldevents.WindowToken
}

func newRecordingCooldown() *recordingCooldown {
	return &recordingCooldown{DeliveryCooldownTracker: ldevents.NewDeliveryCooldownTracker()}
}

func (r *recordingCooldown) BeginDelivery() ldevents.WindowToken {
	token := r.DeliveryCooldownTracker.BeginDelivery()
	r.mu.Lock()
	r.issued = append(r.issued, token)
	r.mu.Unlock()
	return token
}

func (r *recordingCooldown) record(kind string, token ldevents.WindowToken) {
	r.mu.Lock()
	r.outcomes = append(r.outcomes, recordedOutcome{kind, token})
	r.mu.Unlock()
}

func (r *recordingCooldown) RecordSuccess(token ldevents.WindowToken) bool {
	r.record("success", token)
	return r.DeliveryCooldownTracker.RecordSuccess(token)
}

func (r *recordingCooldown) RecordFailure(token ldevents.WindowToken) {
	r.record("failure", token)
	r.DeliveryCooldownTracker.RecordFailure(token)
}

func (r *recordingCooldown) RecordUnexpectedFailure(token ldevents.WindowToken) (time.Duration, bool) {
	r.record("unexpected", token)
	return r.DeliveryCooldownTracker.RecordUnexpectedFailure(token)
}

// lastOutcome reports the most recent outcome and whether its token is the most recently issued one.
func (r *recordingCooldown) lastOutcome() (kind string, latestToken bool, count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.outcomes) == 0 {
		return "", false, 0
	}
	last := r.outcomes[len(r.outcomes)-1]
	return last.kind, len(r.issued) > 0 && last.token == r.issued[len(r.issued)-1], len(r.outcomes)
}

// optionCooldown makes the publisher use the given cooldown tracker.
type optionCooldown struct{ cooldown deliveryCooldown }

//nolint:unparam // the error result is required by the OptionType interface
func (o optionCooldown) apply(p *HTTPEventPublisher) error {
	p.cooldown = o.cooldown
	return nil
}

// Each delivery's outcome reaches the tracker as the matching record call, with the token issued
// for that flush: a success, a recoverable failure (503), and an unexpected failure (401). A reset
// before each flush gives every flush a distinct token, so an outcome reported under an earlier
// flush's token would fail the check. A token taken afresh when the outcome arrives would equal
// the flush's token here; TestHTTPEventPublisherCooldownRotationMidFlushDoesNotReopenWindow covers
// that.
func TestHTTPEventPublisherRecordsEachOutcomeOnTheTracker(t *testing.T) {
	cooldown := newRecordingCooldown()
	h := &countingFlipHandler{}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			optionCooldown{cooldown: cooldown})
		defer publisher.Close()

		for i, c := range []struct {
			status int
			kind   string
		}{
			{http.StatusAccepted, "success"},
			{http.StatusServiceUnavailable, "failure"},
			{http.StatusUnauthorized, "unexpected"},
		} {
			cooldown.Reset()
			h.setStatus(c.status)
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"x"`))
			publisher.Flush()
			assert.Eventually(t, func() bool {
				_, _, count := cooldown.lastOutcome()
				return count == i+1
			}, 5*time.Second, 10*time.Millisecond, "the HTTP %d delivery's outcome should be recorded", c.status)
			kind, latestToken, _ := cooldown.lastOutcome()
			assert.Equal(t, c.kind, kind, "HTTP %d", c.status)
			assert.True(t, latestToken, "HTTP %d's outcome is reported under its flush's token", c.status)
		}
	})
}

func TestHTTPEventPublisherCooldownDiscardsDuringWindow(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		// First delivery gets a 401: recorded as a real failed send, and it opens a cooldown window.
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool {
			_, failed, _ := rec.counts()
			return failed >= 1
		}, 2*time.Second, 10*time.Millisecond, "the 401 should be recorded as a failed send")
		status, ok := rec.lastFailedStatus()
		assert.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, status, "the triggering failure carries its real status, not a discard")

		// With a window open, further flushes are discarded without a delivery attempt.
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"inWindow"`))
			publisher.Flush()
			_, _, discarded := rec.counts()
			return discarded > 0
		}, 2*time.Second, 10*time.Millisecond, "events should be discarded while delivery is cooling down")
		assert.Equal(t, 1, h.count(), "a discarded batch makes no delivery attempt")
	})
}

func TestHTTPEventPublisherCooldownResetOnCredentialRotation(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		// Drive into cooldown.
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e"`))
			publisher.Flush()
			_, _, discarded := rec.counts()
			return discarded > 0
		}, 2*time.Second, 10*time.Millisecond, "should enter cooldown after the 401")

		// Rotating the credential fixes the key and must reset the cooldown immediately; the window is
		// minutes long, so a success here can only mean it was reset, not that it expired.
		h.setStatus(http.StatusAccepted)
		publisher.ReplaceCredential(config.SDKKey("new-key"))
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"afterRotation"`))
		publisher.Flush()
		assert.Eventually(t, func() bool {
			sent, _, _ := rec.counts()
			return sent >= 1
		}, 2*time.Second, 10*time.Millisecond, "credential rotation should reset the cooldown and let delivery resume at once")
	})
}

// The first in-window discard warns and the rest log at debug, until the next window opens.
func TestHTTPEventPublisherCooldownDiscardWarnsOncePerWindow(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}
	logger, logs := logtest.NewMockLogger()
	logs.SetLevel(slog.LevelDebug)
	const discardWarning = "discarding events while event delivery is cooling down after an unexpected failure"
	countWarnings := func() int {
		n := 0
		for _, m := range logs.Messages(slog.LevelWarn) {
			if strings.Contains(m, discardWarning) {
				n++
			}
		}
		return n
	}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), logger,
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		discard := func(atLeast int) {
			assert.Eventually(t, func() bool {
				publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"x"`))
				publisher.Flush()
				_, _, discarded := rec.counts()
				return discarded >= atLeast
			}, 2*time.Second, 10*time.Millisecond)
		}

		// The 401 opens a window; several discards in it produce one warning.
		discard(3)
		assert.Equal(t, 1, countWarnings(), "only the first discard in a window warns")

		// A rotation to a key the endpoint also rejects resets the cooldown, and the next delivery's
		// 401 opens a new window, which warns again.
		_, failedBefore, _ := rec.counts()
		publisher.ReplaceCredential(config.SDKKey("also-rejected"))
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"probe"`))
			publisher.Flush()
			_, failed, _ := rec.counts()
			return failed > failedBefore
		}, 2*time.Second, 10*time.Millisecond, "the first delivery after the rotation should be attempted")
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"x"`))
			publisher.Flush()
			return countWarnings() == 2
		}, 2*time.Second, 10*time.Millisecond, "a new window warns again")
		assert.Equal(t, 2, countWarnings(), "and only once")
	})
}

// rotatingEventMetrics calls onDiscard once, from the flush that makes the first in-cooldown
// discard, so a test can replace the credential part way through a flush.
type rotatingEventMetrics struct {
	testEventMetrics
	once      sync.Once
	onDiscard func()
}

func (m *rotatingEventMetrics) RecordEventsFailedSend(count int, metadata EventSendFailureMetadata) {
	m.testEventMetrics.RecordEventsFailedSend(count, metadata)
	if metadata.DiscardedInCooldown && m.onDiscard != nil {
		m.once.Do(m.onDiscard)
	}
}

// A credential replaced part way through a flush must not let a later queue in that flush, still
// sending with the old key, open a new window against the new key.
func TestHTTPEventPublisherCooldownRotationMidFlushDoesNotReopenWindow(t *testing.T) {
	const newKey = "new-key"
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == newKey {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	rec := &rotatingEventMetrics{}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		// The old key is rejected, opening a window.
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 2*time.Second, 10*time.Millisecond)

		// The next flush has two queues. The first is discarded in the window, and the credential is
		// replaced at that point, so the second is sent with the old key and rejected again.
		rec.onDiscard = func() { publisher.ReplaceCredential(config.SDKKey(newKey)) }
		publisher.Publish(EventPayloadMetadata{Tags: "a"}, json.RawMessage(`"x"`))
		publisher.Publish(EventPayloadMetadata{Tags: "b"}, json.RawMessage(`"x"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 2 }, 2*time.Second, 10*time.Millisecond,
			"the queue after the rotation should be sent with the old key")

		// That rejection belongs to the era before the reset, so delivery with the new key proceeds at once.
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"good"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"an old-key failure after the rotation must not open a window against the new key")
		assert.False(t, publisher.cooldown.InCooldown())
	})
}

// A single flush can fan out to several failing metadata queues. Exactly one window must open; the
// ladder must not step once per queue (which would make the window at least 10 minutes). The first
// failure opens the window, and the tracker ignores the rest because they share its now-stale token.
func TestHTTPEventPublisherCooldownMultiQueueFlushOpensSingleWindow(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}
	tags := []string{"a", "b", "c", "d", "e"}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		for _, tag := range tags {
			publisher.Publish(EventPayloadMetadata{Tags: tag}, json.RawMessage(`"x"`))
		}
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= len(tags) }, 2*time.Second, 10*time.Millisecond,
			"every queue's delivery should fail")

		// Each outcome reaches the tracker just after its failed send is counted.
		assert.Eventually(t, publisher.cooldown.InCooldown, 2*time.Second, 10*time.Millisecond)
		assert.Never(t, func() bool { return windowRemaining(publisher.cooldown) > 5*time.Minute }, 200*time.Millisecond, 20*time.Millisecond,
			"a single window opened, not one per queue")
		assert.Greater(t, windowRemaining(publisher.cooldown), 4*time.Minute)
	})
}

// A 413 drops only the oversized payload: one attempt, no retry, no window, and the next payload
// is delivered.
func TestHTTPEventPublisherPayloadTooLargeDoesNotCooldown(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusRequestEntityTooLarge}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 2*time.Second, 10*time.Millisecond)
		status, _ := rec.lastFailedStatus()
		assert.Equal(t, http.StatusRequestEntityTooLarge, status)
		assert.Never(t, func() bool { return h.count() > 1 }, 300*time.Millisecond, 30*time.Millisecond,
			"a 413 must not be retried")
		assert.False(t, publisher.cooldown.InCooldown(), "a 413 must not open a cooldown window")

		h.setStatus(http.StatusAccepted)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e2"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"delivery continues after a 413")
		_, _, discarded := rec.counts()
		assert.Equal(t, 0, discarded)
	})
}

// A recoverable failure (e.g. HTTP 503) fails after retries but must NOT open a cooldown window:
// delivery continues immediately once the endpoint recovers, with no discards.
func TestHTTPEventPublisherRecoverableFailureDoesNotCooldown(t *testing.T) {
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusServiceUnavailable}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 5*time.Second, 10*time.Millisecond,
			"a recoverable failure is recorded as a failed send")

		// If a 503 had opened a window, this would be discarded; it must deliver.
		h.setStatus(http.StatusAccepted)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e2"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 5*time.Second, 10*time.Millisecond,
			"a recoverable failure must not open a cooldown")
		_, _, discarded := rec.counts()
		assert.Equal(t, 0, discarded, "a recoverable failure must not cause any cooldown discards")
	})
}

// Once a window has elapsed, the next flush is a probe: it is delivered, delivery resumes, and the
// resumption is logged.
func TestHTTPEventPublisherCooldownWindowExpiresAndProbeResumesDelivery(t *testing.T) {
	clock := newFakeCooldownClock()
	tracker := ldevents.NewDeliveryCooldownTrackerWithClock(clock.nowFn)
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}
	logger, logs := logtest.NewMockLogger()
	logs.SetLevel(slog.LevelDebug)

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), logger,
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldown{cooldown: tracker})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the 401 should open a window")

		// Within the window, a flush is discarded without a delivery attempt.
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"inWindow"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, _, discarded := rec.counts(); return discarded > 0 }, 2*time.Second, 10*time.Millisecond)
		assert.Equal(t, 1, h.count())

		// After the window, the probe is delivered and ends the cooldown.
		h.setStatus(http.StatusAccepted)
		clock.advance(5*time.Minute + time.Second)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"probe"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"the probe should be delivered once the window has elapsed")
		assert.Equal(t, 2, h.count())
		assert.Eventually(t, func() bool {
			for _, m := range logs.Messages(slog.LevelInfo) {
				if strings.Contains(m, "event delivery resumed after cooldown") {
					return true
				}
			}
			return false
		}, 2*time.Second, 10*time.Millisecond, "the resumption should be logged")
		assert.False(t, tracker.InCooldown())
	})
}

// A probe that fails with another unexpected error opens the next, doubled window. Each window's
// opening is logged at error with the status code and the window's length.
func TestHTTPEventPublisherCooldownFailedProbeDoublesWindow(t *testing.T) {
	clock := newFakeCooldownClock()
	tracker := ldevents.NewDeliveryCooldownTrackerWithClock(clock.nowFn)
	h := &countingFlipHandler{status: http.StatusUnauthorized}
	logger, logs := logtest.NewMockLogger()

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), logger,
			OptionBaseURI(server.URL),
			optionCooldown{cooldown: tracker})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the 401 should open a window")
		assert.Equal(t, 5*time.Minute, windowRemaining(tracker))

		clock.advance(5*time.Minute + time.Second)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"probe"`))
		publisher.Flush()
		assert.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the failed probe should open another window")
		assert.Equal(t, 2, h.count(), "the probe should be attempted")
		assert.Equal(t, 10*time.Minute, windowRemaining(tracker), "the failed probe should double the window")

		// Each delivery goroutine logs just after its window opens, so the two lines can be captured in
		// either order: wait for both, then match them by window length.
		var opened []logtest.Entry
		assert.Eventually(t, func() bool {
			opened = nil
			for _, e := range logs.EntriesForLevel(slog.LevelError) {
				if strings.Contains(e.Message, "event delivery failed with an unexpected error") {
					opened = append(opened, e)
				}
			}
			return len(opened) == 2
		}, 2*time.Second, 10*time.Millisecond, "each window's opening should be logged at error")
		windows := make([]any, 0, len(opened))
		for _, e := range opened {
			assert.Equal(t, int64(http.StatusUnauthorized), e.Attrs["status"])
			windows = append(windows, e.Attrs["cooldown"])
		}
		assert.ElementsMatch(t, []any{5 * time.Minute, 10 * time.Minute}, windows)
	})
}
