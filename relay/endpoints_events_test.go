package relay

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/browser"
	"github.com/launchdarkly/ld-relay/v9/internal/events"
	st "github.com/launchdarkly/ld-relay/v9/internal/sharedtest"
	"github.com/launchdarkly/ld-relay/v9/internal/util"

	ct "github.com/launchdarkly/go-configtypes"
	helpers "github.com/launchdarkly/go-test-helpers/v3"
	m "github.com/launchdarkly/go-test-helpers/v3/matchers"

	"github.com/stretchr/testify/assert"
)

type publishedEvent struct {
	url     string
	data    []byte
	authKey string
}

type relayEventsTestParams struct {
	relayTestParams
	publishedEvents chan publishedEvent
}

func (p relayEventsTestParams) requirePublishedEvent(t *testing.T, data []byte) publishedEvent {
	event := helpers.RequireValue(t, p.publishedEvents, time.Second*3)
	uncompressed, err := util.DecompressGzipData(event.data)
	assert.NoError(t, err)
	assert.JSONEq(t, string(data), string(uncompressed))
	return event
}

// Runs some code against a new Relay instance that is set up with the specified configuration, along with a
// test server to receive any events that are proxied by Relay.
func relayEventsTest(t *testing.T, config c.Config, action func(relayEventsTestParams)) {
	eventsCh := make(chan publishedEvent, 10)

	eventsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		eventsCh <- publishedEvent{url: req.URL.String(), data: data, authKey: req.Header.Get("Authorization")}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer eventsServer.Close()

	config.Events.SendEvents = true
	config.Events.EventsURI, _ = ct.NewOptURLAbsoluteFromString(eventsServer.URL)
	config.Events.FlushInterval = ct.NewOptDuration(time.Second)

	withStartedRelay(t, config, func(pBase relayTestParams) {
		p := relayEventsTestParams{
			relayTestParams: pBase,
			publishedEvents: eventsCh,
		}
		action(p)
	})
}

func makeTestFeatureEventPayload(userKey string) []byte {
	event := map[string]interface{}{
		"kind":         "feature",
		"creationDate": 0,
		"key":          "flag-key",
		"version":      1,
		"variation":    0,
		"value":        true,
		"userKey":      userKey,
	}
	data, _ := json.Marshal([]interface{}{event})
	return data
}

func TestEndpointsEventProxyServerSide(t *testing.T) {
	env := st.EnvMain
	sdkKey := env.Config.SDKKey
	var config c.Config
	config.Environment = st.MakeEnvConfigs(env)
	body := makeTestFeatureEventPayload("me")

	makeRequest := func(authKey c.SDKKey) *http.Request {
		header := make(http.Header)
		header.Set("Authorization", string(authKey))
		header.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
		return st.BuildRequest("POST", "http://localhost/bulk", body, header)
	}

	relayEventsTest(t, config, func(p relayEventsTestParams) {
		t.Run("bulk post", func(t *testing.T) {
			r := makeRequest(sdkKey)
			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
				event := p.requirePublishedEvent(t, body)
				assert.Equal(t, "/bulk", event.url)
				assert.Equal(t, string(sdkKey), event.authKey)
			}
		})

		t.Run("unknown SDK key", func(t *testing.T) {
			r := makeRequest(st.UndefinedSDKKey)
			result, _ := st.DoRequest(r, p.relay)

			assert.Equal(t, http.StatusUnauthorized, result.StatusCode)
		})

		t.Run("diagnostics forwarding", func(t *testing.T) {
			eventData := []byte(`{"kind":"diagnostic"}`)
			header := make(http.Header)
			header.Set("Content-Type", "application/json")
			header.Set("Authorization", string(sdkKey))
			r := st.BuildRequest("POST", "http://localhost/diagnostic", eventData, header)
			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
				event := p.requirePublishedEvent(t, eventData)
				assert.Equal(t, "/diagnostic", event.url)
				assert.Equal(t, string(sdkKey), event.authKey)
			}
		})
	})

	t.Run("events disabled", func(t *testing.T) {
		withStartedRelay(t, config, func(p relayTestParams) {
			r := makeRequest(sdkKey)
			result, _ := st.DoRequest(r, p.relay)
			assert.Equal(t, http.StatusServiceUnavailable, result.StatusCode)
		})
	})
}

func TestEndpointsEventProxyMobile(t *testing.T) {
	env := st.EnvMobile
	mobileKey := env.Config.MobileKey
	var config c.Config
	config.Environment = st.MakeEnvConfigs(env)

	bulkEndpoints := []string{"/mobile/events", "/mobile/events/bulk"}

	makeBody := func(i int) []byte {
		return makeTestFeatureEventPayload(fmt.Sprintf("me%d", i))
	}

	makeRequest := func(path string, body []byte, authKey c.MobileKey) *http.Request {
		url := "http://localhost" + path
		header := make(http.Header)
		header.Set("Authorization", string(authKey))
		header.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
		return st.BuildRequest("POST", url, body, header)
	}

	relayEventsTest(t, config, func(p relayEventsTestParams) {
		for i, path := range bulkEndpoints {
			body := makeBody(i)

			t.Run("bulk post "+path, func(t *testing.T) {
				r := makeRequest(path, body, mobileKey)
				result, _ := st.DoRequest(r, p.relay)

				if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
					event := p.requirePublishedEvent(t, body)
					assert.Equal(t, "/mobile", event.url)
					assert.Equal(t, string(mobileKey), event.authKey)
				}
			})

			t.Run("unknown SDK key", func(t *testing.T) {
				r := makeRequest(path, body, st.UndefinedMobileKey)
				result, _ := st.DoRequest(r, p.relay)

				assert.Equal(t, http.StatusUnauthorized, result.StatusCode)
			})
		}

		t.Run("diagnostics forwarding", func(t *testing.T) {
			eventData := []byte(`{"kind":"diagnostic"}`)
			header := make(http.Header)
			header.Set("Authorization", string(mobileKey))
			r := st.BuildRequest("POST", "http://localhost/mobile/events/diagnostic", eventData, header)
			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
				event := p.requirePublishedEvent(t, eventData)
				assert.Equal(t, "/mobile/events/diagnostic", event.url)
				assert.Equal(t, string(mobileKey), event.authKey)
			}
		})
	})

	t.Run("events disabled", func(t *testing.T) {
		withStartedRelay(t, config, func(p relayTestParams) {
			for i, path := range bulkEndpoints {
				t.Run("bulk post "+path, func(t *testing.T) {
					r := makeRequest(path, makeBody(i), mobileKey)
					result, _ := st.DoRequest(r, p.relay)
					assert.Equal(t, http.StatusServiceUnavailable, result.StatusCode)
				})
			}
		})
	})
}

func TestEndpointsEventProxyJSClient(t *testing.T) {
	env := st.EnvClientSide
	envID := env.Config.EnvID
	eventData := makeTestFeatureEventPayload("me")

	specs := []endpointTestParams{
		{"post events", "POST", "/events/bulk/$ENV", eventData, envID, http.StatusAccepted, st.ExpectNoBody()},
		{
			"get events image", "GET", "/a/$ENV.gif?d=$DATA", eventData, envID, http.StatusOK,
			st.ExpectBody(string(browser.Transparent1PixelImageData)),
		},
	}

	var config c.Config
	config.Environment = st.MakeEnvConfigs(env)

	relayEventsTest(t, config, func(p relayEventsTestParams) {
		for _, spec := range specs {
			s := spec
			t.Run(s.name, func(t *testing.T) {
				t.Run("success", func(t *testing.T) {
					r := s.request()
					if s.method != "GET" {
						r.Header.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
					}
					result, body := st.DoRequest(r, p.relay)

					if assert.Equal(t, s.expectedStatus, result.StatusCode) {
						st.AssertNonStreamingHeaders(t, result.Header)
						st.AssertExpectedCORSHeaders(t, result, s.method, "*")
						m.In(t).Assert(body, s.bodyMatcher)

						event := p.requirePublishedEvent(t, eventData)
						assert.Equal(t, fmt.Sprintf("/events/bulk/%s", envID), event.url)
						assert.Equal(t, "", event.authKey)
					}
				})

				t.Run("unknown environment ID", func(t *testing.T) {
					s1 := s
					s1.credential = st.UndefinedEnvID
					r := s1.request()
					if s1.method != "GET" {
						r.Header.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
					}
					result, _ := st.DoRequest(r, p.relay)

					assert.Equal(t, http.StatusNotFound, result.StatusCode)
				})

				t.Run("options", func(t *testing.T) {
					st.AssertEndpointSupportsOptionsRequest(t, p.relay, s.localURL(), s.method)
				})
			})
		}

		t.Run("diagnostics forwarding", func(t *testing.T) {
			expectedPath := fmt.Sprintf("/events/diagnostic/%s", envID)
			eventData := []byte(`{"kind":"diagnostic"}`)
			header := make(http.Header)
			header.Set("Content-Type", "application/json")
			r := st.BuildRequest("POST", "http://localhost"+expectedPath, eventData, header)
			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
				event := p.requirePublishedEvent(t, eventData)
				assert.Equal(t, expectedPath, event.url)
				assert.Equal(t, "", event.authKey)
			}
		})

		// A browser SDK that compresses its event payload sends Content-Encoding: gzip.
		// That header is not CORS-safelisted, so the browser first sends a preflight that
		// asks whether it may be sent. The preflight must be answered with the header in
		// Access-Control-Allow-Headers, and the following request must be decompressed.
		t.Run("preflight allows Content-Encoding", func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("Origin", "http://example.com")
			headers.Set("Access-Control-Request-Method", "POST")
			headers.Set("Access-Control-Request-Headers", "content-encoding")
			url := fmt.Sprintf("http://localhost/events/bulk/%s", envID)
			r := st.BuildRequest("OPTIONS", url, nil, headers)

			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusOK, result.StatusCode) {
				allowed := result.Header.Get("Access-Control-Allow-Headers")
				assert.True(t, headerListContains(allowed, "Content-Encoding"),
					"Access-Control-Allow-Headers %q must include Content-Encoding", allowed)
			}
		})

		t.Run("gzip-compressed body", func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("Content-Encoding", "gzip")
			headers.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
			url := fmt.Sprintf("http://localhost/events/bulk/%s", envID)
			r := st.BuildRequest("POST", url, gzipBytes(t, eventData), headers)

			result, _ := st.DoRequest(r, p.relay)

			if assert.Equal(t, http.StatusAccepted, result.StatusCode) {
				event := p.requirePublishedEvent(t, eventData)
				assert.Equal(t, fmt.Sprintf("/events/bulk/%s", envID), event.url)
			}
		})
	})

	t.Run("events disabled", func(t *testing.T) {
		withStartedRelay(t, config, func(p relayTestParams) {
			for _, spec := range specs {
				s := spec
				t.Run(s.name, func(t *testing.T) {
					r := s.request()
					if s.method != "GET" {
						r.Header.Set(events.EventSchemaHeader, strconv.Itoa(events.SummaryEventsSchemaVersion))
					}
					result, _ := st.DoRequest(r, p.relay)
					assert.Equal(t, http.StatusServiceUnavailable, result.StatusCode)
				})
			}
		})
	})
}

// gzipBytes returns data compressed with gzip, for request bodies that use
// Content-Encoding: gzip.
func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// headerListContains reports whether a comma-separated header list contains name,
// ignoring case and surrounding whitespace.
func headerListContains(list, name string) bool {
	for _, h := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(h), name) {
			return true
		}
	}
	return false
}
