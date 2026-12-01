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
		// The flag is reset just after the window opens, so a discard racing that reset can log at
		// debug and the warning comes on the next discard instead.
		assert.Eventually(t, func() bool {
			publisher.Publish(EventPayloadMetadata{}, json.RawMessage(`"x"`))
			publisher.Flush()
			return countWarnings() == 2
		}, 2*time.Second, 10*time.Millisecond, "a new window warns again")
		assert.Equal(t, 2, countWarnings(), "and only once")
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
