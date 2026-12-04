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

	"github.com/launchdarkly/go-test-helpers/v3/httphelpers"

	"github.com/stretchr/testify/assert"
)

// optionCooldownNow overrides the publisher's cooldown clock so tests can drive cooldown windows
// deterministically without waiting real time.
type optionCooldownNow struct{ now func() time.Time }

//nolint:unparam // the error result is required by the OptionType interface
func (o optionCooldownNow) apply(p *HTTPEventPublisher) error {
	if o.now != nil {
		p.nowFn = o.now
	}
	return nil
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

// cooldownState reads the publisher's cooldown under its lock. Outcomes are recorded on delivery
// goroutines after the metrics, so tests that step the clock wait on this rather than on the counts.
func cooldownState(p *HTTPEventPublisher) (attempts, streak int, remaining time.Duration) {
	p.cooldown.mu.Lock()
	defer p.cooldown.mu.Unlock()
	return p.cooldown.t.attempts, p.cooldown.t.consecutiveSuccesses, p.cooldown.t.remaining()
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

func TestHTTPEventPublisherCooldownBacksOffAndResumes(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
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

		// Fix the endpoint and let the window elapse: delivery resumes on its own (not permanently disabled).
		h.setStatus(http.StatusAccepted)
		clock.Advance(90 * time.Minute)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"afterWindow"`))
		publisher.Flush()
		assert.Eventually(t, func() bool {
			sent, _, _ := rec.counts()
			return sent >= 1
		}, 2*time.Second, 10*time.Millisecond, "delivery should resume after the cooldown window elapses")
	})
}

func TestHTTPEventPublisherCooldownClearedOnCredentialRotation(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		// Drive into cooldown.
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e"`))
			publisher.Flush()
			_, _, discarded := rec.counts()
			return discarded > 0
		}, 2*time.Second, 10*time.Millisecond, "should enter cooldown after the 401")

		// Rotating the credential fixes the key and must clear the cooldown immediately, without
		// advancing the clock, so a success here can only mean the window was cleared, not expired.
		h.setStatus(http.StatusAccepted)
		publisher.ReplaceCredential(config.SDKKey("new-key"))
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"afterRotation"`))
		publisher.Flush()
		assert.Eventually(t, func() bool {
			sent, _, _ := rec.counts()
			return sent >= 1
		}, 2*time.Second, 10*time.Millisecond, "credential rotation should clear the cooldown and let delivery resume at once")
	})
}

// The first in-window discard warns and the rest log at debug, until the next window opens.
func TestHTTPEventPublisherCooldownDiscardWarnsOncePerWindow(t *testing.T) {
	clock := newFakeClock()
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
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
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

		// The window elapses, the probe 401s again and opens a new window, which warns again.
		clock.Advance(6 * time.Minute)
		_, failedBefore, _ := rec.counts()
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"probe"`))
			publisher.Flush()
			_, failed, _ := rec.counts()
			return failed > failedBefore
		}, 2*time.Second, 10*time.Millisecond, "the probe after the window should be attempted")
		// The flag is reset under the cooldown's lock as the window opens, so the new window's first
		// discard warns exactly once.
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
	clock := newFakeClock()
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
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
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

		// That rejection belongs to the cleared era, so delivery with the new key proceeds at once.
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"good"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"an old-key failure after the rotation must not open a window against the new key")
		assert.False(t, publisher.cooldown.inCooldown())
	})
}

// A single flush can fan out to several failing metadata queues. They share one era, so exactly one
// window must open; the ladder must not step once per queue (which would make the window >= 10 min).
func TestHTTPEventPublisherCooldownMultiQueueFlushOpensSingleWindow(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		for _, tag := range []string{"a", "b", "c", "d", "e"} {
			publisher.Publish(EventPayloadMetadata{Tags: tag}, json.RawMessage(`"x"`))
		}
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 2*time.Second, 10*time.Millisecond)
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{Tags: "probe"}, json.RawMessage(`"x"`))
			publisher.Flush()
			_, _, discarded := rec.counts()
			return discarded > 0
		}, 2*time.Second, 10*time.Millisecond, "should be cooling down")

		// Just shy of 5 minutes, still cooling down: a flip to success must not deliver yet. If the
		// ladder had double-stepped per queue, the window would be >= 10 minutes and this would also hold.
		clock.Advance(4*time.Minute + 59*time.Second)
		h.setStatus(http.StatusAccepted)
		sentBefore, _, _ := rec.counts()
		publisher.Publish(EventPayloadMetadata{Tags: "a"}, json.RawMessage(`"y"`))
		publisher.Flush()
		assert.Never(t, func() bool { sent, _, _ := rec.counts(); return sent > sentBefore }, 300*time.Millisecond, 30*time.Millisecond,
			"must still be in the single 5-minute window")

		// Just past the single 5-minute rung, delivery resumes.
		clock.Advance(2 * time.Second)
		publisher.Publish(EventPayloadMetadata{Tags: "a"}, json.RawMessage(`"z"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"resumes just past the single 5-minute window, proving the ladder stepped once, not once per queue")
	})
}

// The publisher steps the ladder through the tracker: 5 minutes, 10 minutes after a failed probe,
// and back to 5 minutes once two consecutive deliveries succeed.
func TestHTTPEventPublisherCooldownLadderSteps(t *testing.T) {
	clock := newFakeClock()
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		deliver := func() {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"x"`))
			publisher.Flush()
		}
		expectWindow := func(attempts int, window time.Duration) {
			assert.Eventually(t, func() bool {
				a, _, r := cooldownState(publisher)
				return a == attempts && r == window
			}, 2*time.Second, 10*time.Millisecond, "expected a %s window after %d failed probes", window, attempts)
		}
		expectStreak := func(streak int) {
			assert.Eventually(t, func() bool {
				_, s, _ := cooldownState(publisher)
				return s == streak
			}, 2*time.Second, 10*time.Millisecond, "expected %d consecutive successes", streak)
		}

		deliver()
		expectWindow(1, 5*time.Minute)

		clock.Advance(5*time.Minute + time.Second)
		deliver()
		expectWindow(2, 10*time.Minute)

		clock.Advance(10*time.Minute + time.Second)
		h.setStatus(http.StatusAccepted)
		deliver()
		expectStreak(1)
		deliver()
		expectStreak(2)
		attempts, _, _ := cooldownState(publisher)
		assert.Equal(t, 0, attempts, "two consecutive successes reset the ladder")

		h.setStatus(http.StatusUnauthorized)
		deliver()
		expectWindow(1, 5*time.Minute)
	})
}

// A 413 drops only the oversized payload: one attempt, no retry, no window, and the next payload
// is delivered.
func TestHTTPEventPublisherPayloadTooLargeDoesNotCooldown(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusRequestEntityTooLarge}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 2*time.Second, 10*time.Millisecond)
		status, _ := rec.lastFailedStatus()
		assert.Equal(t, http.StatusRequestEntityTooLarge, status)
		assert.Never(t, func() bool { return h.count() > 1 }, 300*time.Millisecond, 30*time.Millisecond,
			"a 413 must not be retried")
		_, _, remaining := cooldownState(publisher)
		assert.Equal(t, time.Duration(0), remaining, "a 413 must not open a cooldown window")

		h.setStatus(http.StatusAccepted)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e2"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 2*time.Second, 10*time.Millisecond,
			"delivery continues after a 413")
		_, _, discarded := rec.counts()
		assert.Equal(t, 0, discarded)
	})
}

// After a window ends, a flush that fans out to several failing queues is one probe round: the
// ladder steps once, to 10 minutes, not once per queue.
func TestHTTPEventPublisherCooldownMultiQueueProbeStepsLadderOnce(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusUnauthorized}
	tags := []string{"a", "b", "c", "d", "e"}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		flushAll := func() {
			for _, tag := range tags {
				publisher.Publish(EventPayloadMetadata{Tags: tag}, json.RawMessage(`"x"`))
			}
			publisher.Flush()
		}

		expectWindow := func(attempts int, window time.Duration, failedTotal int) {
			assert.Eventually(t, func() bool {
				_, failed, _ := rec.counts()
				a, _, r := cooldownState(publisher)
				return failed >= failedTotal && a == attempts && r == window
			}, 2*time.Second, 10*time.Millisecond, "expected a %s window after %d failed probe rounds", window, attempts)
			// The rest of the round's outcomes are stale, so the ladder must not step again.
			assert.Never(t, func() bool { a, _, _ := cooldownState(publisher); return a != attempts }, 200*time.Millisecond, 20*time.Millisecond)
		}

		flushAll()
		expectWindow(1, 5*time.Minute, len(tags))

		clock.Advance(5*time.Minute + time.Second)
		flushAll()
		expectWindow(2, 10*time.Minute, 2*len(tags))
	})
}

// A recoverable failure (e.g. HTTP 503) fails after retries but must NOT open a cooldown window:
// delivery continues immediately once the endpoint recovers, with no discards.
func TestHTTPEventPublisherRecoverableFailureDoesNotCooldown(t *testing.T) {
	clock := newFakeClock()
	rec := &testEventMetrics{}
	h := &countingFlipHandler{status: http.StatusServiceUnavailable}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		publisher, _ := NewHTTPEventPublisher(testSDKKey, defaultHTTPConfig(), slog.Default(),
			OptionBaseURI(server.URL),
			OptionEventMetrics{EventMetrics: rec},
			optionCooldownNow{now: clock.Now})
		defer publisher.Close()

		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e1"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { _, failed, _ := rec.counts(); return failed >= 1 }, 5*time.Second, 10*time.Millisecond,
			"a recoverable failure is recorded as a failed send")

		// No clock advance: if a 503 had opened a window, this would be discarded; it must deliver.
		h.setStatus(http.StatusAccepted)
		publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"e2"`))
		publisher.Flush()
		assert.Eventually(t, func() bool { sent, _, _ := rec.counts(); return sent >= 1 }, 5*time.Second, 10*time.Millisecond,
			"a recoverable failure must not open a cooldown")
		_, _, discarded := rec.counts()
		assert.Equal(t, 0, discarded, "a recoverable failure must not cause any cooldown discards")
	})
}
