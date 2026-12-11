package events

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/httpconfig"
	"github.com/launchdarkly/ld-relay/v9/internal/logging/logtest"

	configtypes "github.com/launchdarkly/go-configtypes"
	helpers "github.com/launchdarkly/go-test-helpers/v3"
	"github.com/launchdarkly/go-test-helpers/v3/httphelpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const summarizingCooldownEvent = `{"kind": "custom", "creationDate": 1000, "key": "eventkey", "user": {"key": "userkey"}}`

// keyedEventsHandler rejects the old credential with a 401 and accepts any other, reporting each
// request's Authorization header. If holdOld is set, it holds the first request with the old
// credential until release is closed.
type keyedEventsHandler struct {
	oldKey   string
	requests chan string
	holdOld  bool
	release  chan struct{}
	held     sync.Once
}

func (h *keyedEventsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	h.requests <- auth
	if auth != h.oldKey {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if h.holdOld {
		h.held.Do(func() { <-h.release })
	}
	w.WriteHeader(http.StatusUnauthorized)
}

// newTestSummarizingRelay creates a summarizing relay that sends to server. A nil logger means
// slog.Default().
func newTestSummarizingRelay(t *testing.T, server *httptest.Server, key config.SDKKey, metrics EventMetrics,
	logger *slog.Logger) *eventSummarizingRelay {
	if logger == nil {
		logger = slog.Default()
	}
	httpConfig, err := httpconfig.NewHTTPConfig(config.ProxyConfig{}, config.HTTPConfig{}, nil, "", slog.Default())
	require.NoError(t, err)
	eventsConfig := config.EventsConfig{
		SendEvents:    true,
		FlushInterval: configtypes.NewOptDuration(time.Hour),
	}
	eventsConfig.EventsURI, _ = configtypes.NewOptURLAbsoluteFromString(server.URL)
	wrapper, _ := makeDataDestinationWrapper()
	return newEventSummarizingRelay(eventsConfig, httpConfig, key, wrapper, logger, "/bulk", 0, metrics)
}

// useCooldownClock makes the summarizing relay's queues create trackers that read the given clock.
func useCooldownClock(er *eventSummarizingRelay, clock *fakeCooldownClock) {
	er.lock.Lock()
	er.cooldownClock = clock.nowFn
	er.lock.Unlock()
}

// summarizingQueue returns the queue for the given metadata, which must already exist.
func summarizingQueue(er *eventSummarizingRelay, metadata EventPayloadMetadata) *eventSummarizingRelayQueue {
	er.lock.Lock()
	defer er.lock.Unlock()
	return er.queues[metadata]
}

func enqueueAndFlush(er *eventSummarizingRelay) {
	er.enqueue(EventPayloadMetadata{}, []json.RawMessage{json.RawMessage(summarizingCooldownEvent)})
	er.flush()
}

// awaitSummarizingCooldown waits until the default queue's tracker has a window open, which means
// the old credential's 401 has reached the queue's event processor.
func awaitSummarizingCooldown(t *testing.T, er *eventSummarizingRelay) {
	tracker := summarizingQueue(er, EventPayloadMetadata{}).cooldownTracker
	require.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond,
		"the old credential's 401 should open a cooldown window")
}

// Replacing the credential must reset the summarizing path's cooldown, as it does the verbatim
// path's: delivery resumes at once with the new credential instead of waiting out the window.
func TestSummarizingRelayCredentialRotationResetsCooldown(t *testing.T) {
	const oldKey, newKey = config.SDKKey("old-key"), config.SDKKey("new-key")
	h := &keyedEventsHandler{oldKey: string(oldKey), requests: make(chan string, 100)}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		er := newTestSummarizingRelay(t, server, oldKey, nil, nil)
		defer er.close()

		enqueueAndFlush(er)
		assert.Equal(t, string(oldKey), helpers.RequireValue(t, h.requests, time.Second))
		awaitSummarizingCooldown(t, er)

		er.replaceCredential(newKey)
		enqueueAndFlush(er)
		assert.Equal(t, string(newKey), helpers.RequireValue(t, h.requests, time.Second),
			"delivery should resume at once with the new credential")
	})
}

// A 401 for a delivery that was sent with the old credential and is still in flight when the
// credential is replaced must not open a window against the new credential.
func TestSummarizingRelayStaleOldCredentialFailureDoesNotCoolDownNewCredential(t *testing.T) {
	const oldKey, newKey = config.SDKKey("old-key"), config.SDKKey("new-key")
	h := &keyedEventsHandler{oldKey: string(oldKey), requests: make(chan string, 100), holdOld: true, release: make(chan struct{})}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		metrics := &testEventMetrics{}
		er := newTestSummarizingRelay(t, server, oldKey, metrics, nil)
		defer er.close()

		er.enqueue(EventPayloadMetadata{}, []json.RawMessage{json.RawMessage(summarizingCooldownEvent)})
		flushed := make(chan bool, 1)
		processor := summarizingQueue(er, EventPayloadMetadata{}).eventProcessor
		go func() { flushed <- processor.FlushBlocking(5 * time.Second) }()
		assert.Equal(t, string(oldKey), helpers.RequireValue(t, h.requests, time.Second))

		// The old credential's delivery is held in flight while the credential is replaced, then
		// rejected. The blocking flush returns only after the flush worker has handed the 401 to the
		// processor, and the processor handles results before its next message, so the next flush
		// below cannot race the rejection.
		er.replaceCredential(newKey)
		close(h.release)
		require.True(t, helpers.RequireValue(t, flushed, 5*time.Second), "the old credential's delivery should complete")

		enqueueAndFlush(er)
		assert.Equal(t, string(newKey), helpers.RequireValue(t, h.requests, time.Second),
			"the stale 401 must not have opened a window against the new credential")
	})
}

// Once a window has elapsed, the next flush is a probe: it is delivered, delivery resumes, and the
// resumption is logged.
func TestSummarizingRelayCooldownWindowExpiresAndProbeResumesDelivery(t *testing.T) {
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		clock := newFakeCooldownClock()
		metrics := &testEventMetrics{}
		logger, logs := logtest.NewMockLogger()
		er := newTestSummarizingRelay(t, server, testSDKKey, metrics, logger)
		defer er.close()
		useCooldownClock(er, clock)

		enqueueAndFlush(er)
		tracker := summarizingQueue(er, EventPayloadMetadata{}).cooldownTracker
		require.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the 401 should open a window")

		// Within the window, a flush is discarded without a delivery attempt.
		enqueueAndFlush(er)
		assert.Eventually(t, func() bool { _, _, discarded := metrics.counts(); return discarded > 0 }, 2*time.Second, 10*time.Millisecond,
			"the in-window flush should be discarded")
		assert.Equal(t, 1, h.count(), "a discarded batch makes no delivery attempt")

		// After the window, the probe is delivered and ends the cooldown. Only a recorded success logs
		// the resumption; the clock having passed the window is not enough.
		h.setStatus(http.StatusAccepted)
		clock.advance(5*time.Minute + time.Second)
		enqueueAndFlush(er)
		assert.Eventually(t, func() bool { return h.count() == 2 }, 2*time.Second, 10*time.Millisecond,
			"the probe should be delivered once the window has elapsed")
		assert.Eventually(t, func() bool { return logs.HasMessage(slog.LevelInfo, "Event delivery resumed after cooldown") },
			2*time.Second, 10*time.Millisecond, "the probe's success should end the cooldown")
		assert.False(t, tracker.InCooldown())
	})
}

// A probe that fails with another unexpected error opens the next, doubled window.
func TestSummarizingRelayCooldownFailedProbeDoublesWindow(t *testing.T) {
	h := &countingFlipHandler{status: http.StatusUnauthorized}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		clock := newFakeCooldownClock()
		er := newTestSummarizingRelay(t, server, testSDKKey, nil, nil)
		defer er.close()
		useCooldownClock(er, clock)

		enqueueAndFlush(er)
		tracker := summarizingQueue(er, EventPayloadMetadata{}).cooldownTracker
		require.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the 401 should open a window")
		assert.Equal(t, 5*time.Minute, windowRemaining(tracker))

		clock.advance(5*time.Minute + time.Second)
		enqueueAndFlush(er)
		require.Eventually(t, tracker.InCooldown, 2*time.Second, 10*time.Millisecond, "the failed probe should open another window")
		assert.Equal(t, 2, h.count(), "the probe should be attempted")
		assert.Equal(t, 10*time.Minute, windowRemaining(tracker), "the failed probe should double the window")
	})
}
