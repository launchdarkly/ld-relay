package metrics

import (
	"context"
	"strconv"
	"time"

	ldevents "github.com/launchdarkly/go-sdk-events/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Instruments holds the OTel metric instruments used for recording metrics.
type Instruments struct {
	connections         metric.Int64UpDownCounter // active connections (+1/-1)
	requests            metric.Int64Counter       // cumulative count of requests received
	requestDuration     metric.Float64Histogram   // request duration in seconds
	eventsReceivedBytes metric.Int64Counter       // cumulative bytes of event data received
	eventsDropped       metric.Int64Counter       // cumulative count of events dropped due to capacity overflow
	eventsSent          metric.Int64Counter       // cumulative count of events successfully sent
	eventsFailedSend    metric.Int64Counter       // cumulative count of events that failed to send
	eventsBytesSent     metric.Int64Counter       // cumulative bytes of event payloads successfully sent
	pendingEvents       metric.Int64Gauge         // current number of events pending delivery
	objectsOmitted      metric.Int64Counter       // cumulative count of objects left out of responses
}

// Measure identifies what to record in the usage data Relay reports to LaunchDarkly. The platform
// category lives on here rather than on the OTEL metrics, which no longer carry it.
type Measure struct {
	recordConnections bool
	recordPolling     bool
	platformCategory  string
}

// To avoid having to put nolint:gochecknoglobals on everything here, that linter is excluded
// specifically for this file in .golangci-lint.yml.
var (
	// BrowserConns is a Measure representing the current number of active stream connections from browsers.
	BrowserConns = Measure{recordConnections: true, platformCategory: BrowserPlatformCategory}

	// MobileConns is a Measure representing the current number of active stream connections from mobile SDKs.
	MobileConns = Measure{recordConnections: true, platformCategory: MobilePlatformCategory}

	// ServerConns is a Measure representing the current number of active stream connections from server-side SDKs.
	ServerConns = Measure{recordConnections: true, platformCategory: ServerPlatformCategory}

	// ServerPollingRequests is a Measure representing the total number of polling style requests received from server-side SDKs.
	ServerPollingRequests = Measure{recordPolling: true, platformCategory: ServerPlatformCategory}

	// MobilePollingRequests is a Measure representing the total number of polling requests from mobile SDKs.
	MobilePollingRequests = Measure{recordPolling: true, platformCategory: MobilePlatformCategory}

	// BrowserPollingRequests is a Measure representing the total number of polling requests from browser SDKs.
	BrowserPollingRequests = Measure{recordPolling: true, platformCategory: BrowserPlatformCategory}
)

// NewInstrumentsForTest creates Instruments backed by the given OTel meter.
// This is intended for use by tests outside the metrics package.
func NewInstrumentsForTest(meter metric.Meter) (*Instruments, error) {
	return newInstruments(meter)
}

// newInstruments creates every instrument Relay records against, from the given meter.
func newInstruments(meter metric.Meter) (*Instruments, error) {
	connections, err := meter.Int64UpDownCounter(connMeasureName,
		metric.WithDescription("Number of active HTTP server requests"),
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}
	requests, err := meter.Int64Counter(requestsMeasureName,
		metric.WithDescription("Requests received, counted when the request starts"),
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}
	requestDuration, err := meter.Float64Histogram(requestDurationMeasureName,
		metric.WithDescription("Duration of HTTP server requests"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	eventsReceivedBytes, err := meter.Int64Counter(eventsReceivedMeasureName,
		metric.WithDescription("Bytes of event data received"),
		metric.WithUnit("By"))
	if err != nil {
		return nil, err
	}
	eventsDropped, err := meter.Int64Counter(eventsDroppedMeasureName,
		metric.WithDescription("Events dropped due to capacity overflow"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	eventsSent, err := meter.Int64Counter(eventsSentMeasureName,
		metric.WithDescription("Events successfully sent"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	eventsFailedSend, err := meter.Int64Counter(eventsFailedMeasureName,
		metric.WithDescription("Events that could not be delivered after all retries"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	eventsBytesSent, err := meter.Int64Counter(eventsSentSizeMeasureName,
		metric.WithDescription("Bytes of event payloads successfully sent"),
		metric.WithUnit("By"))
	if err != nil {
		return nil, err
	}
	pendingEvents, err := meter.Int64Gauge(eventsPendingMeasureName,
		metric.WithDescription("Events buffered in the queue"),
		metric.WithUnit("{event}"))
	if err != nil {
		return nil, err
	}
	objectsOmitted, err := meter.Int64Counter(objectsOmittedMeasureName,
		metric.WithDescription("Flags and segments left out of a response because Relay could not encode or parse them"),
		metric.WithUnit("{object}"))
	if err != nil {
		return nil, err
	}
	return &Instruments{
		objectsOmitted:      objectsOmitted,
		connections:         connections,
		requests:            requests,
		requestDuration:     requestDuration,
		eventsReceivedBytes: eventsReceivedBytes,
		eventsDropped:       eventsDropped,
		eventsSent:          eventsSent,
		eventsFailedSend:    eventsFailedSend,
		eventsBytesSent:     eventsBytesSent,
		pendingEvents:       pendingEvents,
	}, nil
}

// RequestInfo contains per-request metadata used as metric attributes.
type RequestInfo struct {
	UserAgent     string
	SDKWrapper    string
	Route         string
	Method        string
	ApplicationID string
	EndpointType  EndpointType
	// Semconv fields populated after handler execution
	StatusCode      int
	URLScheme       string
	ProtocolVersion string
	ErrorType       string
}

// StartActiveRequest records the start of a request: it adds one to launchdarkly.relay.requests,
// increments http.server.active_requests, and returns a function that decrements the latter again. The
// returned function must be called exactly once, when the request is finished.
//
// launchdarkly.relay.requests is counted here, at the start of the request, rather than at the end.
// Streaming requests hold the connection open for an unbounded time, so counting them on completion
// would report a connection minutes or hours after it was made, and never report one that is still
// open. Counting at the start is also what makes the metric a cumulative count of stream connections
// established, once narrowed to the stream endpoint type.
//
// The attribute set is computed once, up front, and shared by all three calls. Anything only known
// after the handler runs (status code, error type) therefore cannot be reported on these metrics: a
// mismatched attribute set between the increment and the decrement would leak a permanently non-zero
// active_requests series. http.server.request.duration carries those attributes instead.
func StartActiveRequest(instruments *Instruments, em *EnvironmentManager, ri RequestInfo) func() {
	if instruments == nil || em == nil {
		return func() {}
	}

	// Built once and shared by every call, so that they can't drift apart.
	attrs := metric.WithAttributeSet(buildRequestAttributes(em.envKVs, em.scope(ri)))
	instruments.requests.Add(context.Background(), 1, attrs)
	instruments.connections.Add(context.Background(), 1, attrs)
	return func() {
		instruments.connections.Add(context.Background(), -1, attrs)
	}
}

// WithStreamConnection runs a function while counting it as an active stream connection in the data
// that Relay reports back to LaunchDarkly.
//
// This is deliberately limited to streaming endpoints, unlike the http.server.active_requests
// instrument, which covers every request Relay serves. LaunchDarkly's notion of a "connection" is a
// held-open stream, so counting polls or event posts here would misreport usage.
func WithStreamConnection(em *EnvironmentManager, ri RequestInfo, f func(), measure Measure) {
	if em == nil || !measure.recordConnections || em.collector == nil {
		f()
		return
	}

	ua, wrapper := sanitizeUsageTagValue(ri.UserAgent), sanitizeUsageTagValue(ri.SDKWrapper)
	em.collector.RecordConnectionChange(measure.platformCategory, ua, wrapper, 1)
	defer em.collector.RecordConnectionChange(measure.platformCategory, ua, wrapper, -1)

	f()
}

// WithCount runs a function and records polling metrics if applicable.
func WithCount(em *EnvironmentManager, ri RequestInfo, f func(), measure Measure) {
	if em != nil && measure.recordPolling && em.collector != nil {
		em.collector.RecordPollingRequest(measure.platformCategory,
			sanitizeUsageTagValue(ri.UserAgent), sanitizeUsageTagValue(ri.SDKWrapper))
	}

	f()
}

// RecordEventsReceivedBytes records the number of event bytes received.
func RecordEventsReceivedBytes(ctx context.Context, instruments *Instruments, em *EnvironmentManager, ri RequestInfo, bytes int64) {
	if em == nil || instruments == nil || bytes <= 0 {
		return
	}
	attrs := buildRequestAttributes(em.envKVs, em.scope(ri))
	instruments.eventsReceivedBytes.Add(ctx, bytes, metric.WithAttributeSet(attrs))
}

// RecordRequestDuration records a request duration measurement with the given attributes.
// Duration is recorded in seconds per OTEL HTTP semantic conventions.
func RecordRequestDuration(ctx context.Context, instruments *Instruments, em *EnvironmentManager, ri RequestInfo, duration time.Duration) {
	if em == nil || instruments == nil {
		return
	}
	attrs := buildDurationAttributes(em.envKVs, em.scope(ri))
	instruments.requestDuration.Record(ctx, duration.Seconds(), metric.WithAttributeSet(attrs))
}

// EventMetricsRecorder implements the EventMetrics interface defined in both the events package
// and go-sdk-events, recording event processing metrics via OTEL instruments. It uses
// environment-level attributes only (relayId, env) since event drops occur asynchronously,
// detached from any specific HTTP request context.
type EventMetricsRecorder struct {
	instruments *Instruments
	envKVs      []attribute.KeyValue // private copy, safe for concurrent read
	envAttrs    attribute.Set        // pre-computed to avoid concurrent sort in attribute.NewSet
}

// RecordDroppedEvents records the number of events dropped due to capacity overflow.
func (r *EventMetricsRecorder) RecordDroppedEvents(count int) {
	if r.instruments == nil || count <= 0 {
		return
	}
	r.instruments.eventsDropped.Add(context.Background(), int64(count), metric.WithAttributeSet(r.envAttrs))
}

// RecordEventsSent records the number of events successfully delivered to the events service.
func (r *EventMetricsRecorder) RecordEventsSent(count int) {
	if r.instruments == nil || count <= 0 {
		return
	}
	r.instruments.eventsSent.Add(context.Background(), int64(count), metric.WithAttributeSet(r.envAttrs))
}

// RecordPendingEvents records the current number of events pending delivery.
func (r *EventMetricsRecorder) RecordPendingEvents(depth int) {
	if r.instruments == nil {
		return
	}
	r.instruments.pendingEvents.Record(context.Background(), int64(depth), metric.WithAttributeSet(r.envAttrs))
}

// RecordEventsBytesSent records the size of event payloads successfully delivered.
func (r *EventMetricsRecorder) RecordEventsBytesSent(bytes int) {
	if r.instruments == nil || bytes <= 0 {
		return
	}
	r.instruments.eventsBytesSent.Add(context.Background(), int64(bytes), metric.WithAttributeSet(r.envAttrs))
}

// RecordEventsFailedSend records the number of events that could not be delivered after all retries.
//
// Every measurement on this instrument is a failure, so it always carries error.type. When the events
// service answered, that is the status code as a string, alongside http.response.status_code. A failure
// that happened before any response -- a network error, a timeout -- reports the unclassified sentinel
// and no status code, because there was none: the metadata reports 0 in that case, and publishing 0 as
// a status code would invent a response that never arrived.
func (r *EventMetricsRecorder) RecordEventsFailedSend(count int, metadata ldevents.EventSendFailureMetadata) {
	if r.instruments == nil || count <= 0 {
		return
	}
	kvs := make([]attribute.KeyValue, len(r.envKVs), len(r.envKVs)+2)
	copy(kvs, r.envKVs)
	if metadata.StatusCode > 0 {
		kvs = append(kvs,
			httpResponseStatusAttrKey.Int(metadata.StatusCode),
			errorTypeAttrKey.String(strconv.Itoa(metadata.StatusCode)),
		)
	} else {
		kvs = append(kvs, errorTypeAttrKey.String(errorTypeOther))
	}
	attrs := attribute.NewSet(kvs...)
	r.instruments.eventsFailedSend.Add(context.Background(), int64(count), metric.WithAttributeSet(attrs))
}

// ObjectMetricsRecorder records the flags and segments that the serving code leaves out of a
// response. It uses environment-level attributes only, because one omission can affect many
// requests and streams.
type ObjectMetricsRecorder struct {
	instruments *Instruments
	envKVs      []attribute.KeyValue // private copy, safe for concurrent read
}

// RecordOmitted records one object that was left out. The kind is flag or segment, and the
// failure is encode or parse.
func (r *ObjectMetricsRecorder) RecordOmitted(kind, failure string) {
	if r == nil || r.instruments == nil {
		return
	}
	attrs := make([]attribute.KeyValue, 0, len(r.envKVs)+2)
	attrs = append(attrs, r.envKVs...)
	attrs = append(attrs, objectKindAttrKey.String(kind), objectFailureAttrKey.String(failure))
	r.instruments.objectsOmitted.Add(context.Background(), 1, metric.WithAttributes(attrs...))
}
