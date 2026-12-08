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

func newTestSummarizingRelay(t *testing.T, server *httptest.Server, key config.SDKKey, metrics EventMetrics) *eventSummarizingRelay {
	httpConfig, err := httpconfig.NewHTTPConfig(config.ProxyConfig{}, config.HTTPConfig{}, nil, "", slog.Default())
	require.NoError(t, err)
	eventsConfig := config.EventsConfig{
		SendEvents:    true,
		FlushInterval: configtypes.NewOptDuration(time.Hour),
	}
	eventsConfig.EventsURI, _ = configtypes.NewOptURLAbsoluteFromString(server.URL)
	wrapper, _ := makeDataDestinationWrapper()
	return newEventSummarizingRelay(eventsConfig, httpConfig, key, wrapper, slog.Default(), "/bulk", 0, metrics)
}

func enqueueAndFlush(er *eventSummarizingRelay) {
	er.enqueue(EventPayloadMetadata{}, []json.RawMessage{json.RawMessage(summarizingCooldownEvent)})
	er.flush()
}

// awaitSummarizingCooldown drives flushes until one is discarded, which means the old credential's
// 401 has opened a window in the queue's event processor.
func awaitSummarizingCooldown(t *testing.T, er *eventSummarizingRelay, requests <-chan string) {
	require.Eventually(t, func() bool {
		enqueueAndFlush(er)
		select {
		case <-requests:
			return false
		case <-time.After(50 * time.Millisecond):
			return true
		}
	}, 2*time.Second, 10*time.Millisecond, "the old credential's 401 should open a cooldown window")
}

// Replacing the credential must reset the summarizing path's cooldown, as it does the verbatim
// path's: delivery resumes at once with the new credential instead of waiting out the window.
func TestSummarizingRelayCredentialRotationResetsCooldown(t *testing.T) {
	const oldKey, newKey = config.SDKKey("old-key"), config.SDKKey("new-key")
	h := &keyedEventsHandler{oldKey: string(oldKey), requests: make(chan string, 100)}

	httphelpers.WithServer(h, func(server *httptest.Server) {
		er := newTestSummarizingRelay(t, server, oldKey, nil)
		defer er.close()

		enqueueAndFlush(er)
		assert.Equal(t, string(oldKey), helpers.RequireValue(t, h.requests, time.Second))
		awaitSummarizingCooldown(t, er, h.requests)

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
		er := newTestSummarizingRelay(t, server, oldKey, metrics)
		defer er.close()

		enqueueAndFlush(er)
		assert.Equal(t, string(oldKey), helpers.RequireValue(t, h.requests, time.Second))

		// The old credential's delivery is held in flight while the credential is replaced, then
		// rejected. The flush worker that sent it records the failed send just before it hands the
		// result to its processor, so waiting for that keeps the next flush from racing the rejection.
		er.replaceCredential(newKey)
		close(h.release)
		require.Eventually(t, func() bool {
			_, failed, _ := metrics.counts()
			return failed > 0
		}, time.Second, 5*time.Millisecond, "the old credential's 401 should reach the processor that sent it")

		enqueueAndFlush(er)
		assert.Equal(t, string(newKey), helpers.RequireValue(t, h.requests, time.Second),
			"the stale 401 must not have opened a window against the new credential")
	})
}
