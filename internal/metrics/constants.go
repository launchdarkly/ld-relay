package metrics

import (
	"net/http"
	"strings"
	"time"

	"github.com/launchdarkly/ld-relay/v9/internal/util"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
)

const (
	// Metric instrument names.
	connMeasureName            = "http.server.active_requests"
	requestsMeasureName        = "launchdarkly.relay.requests"
	requestDurationMeasureName = "http.server.request.duration"
	eventsReceivedMeasureName  = "launchdarkly.relay.events.received.size"
	eventsSentMeasureName      = "launchdarkly.relay.events.sent"
	eventsSentSizeMeasureName  = "launchdarkly.relay.events.sent.size"
	eventsFailedMeasureName    = "launchdarkly.relay.events.failed"
	eventsDroppedMeasureName   = "launchdarkly.relay.events.dropped"
	eventsPendingMeasureName   = "launchdarkly.relay.events.pending"
	objectsOmittedMeasureName  = "launchdarkly.relay.objects.omitted"

	// The initialization-delivery limiter instruments. They are active only when the
	// [Concurrency] limit is configured.
	initSlotsHeldMeasureName         = "launchdarkly.relay.init.slots.held"
	initQueueWaitingMeasureName      = "launchdarkly.relay.init.queue.waiting"
	initAdmittedMeasureName          = "launchdarkly.relay.init.admitted"
	initRejectedMeasureName          = "launchdarkly.relay.init.rejected"
	initDeliveriesMeasureName        = "launchdarkly.relay.init.deliveries"
	initShedsMeasureName             = "launchdarkly.relay.init.sheds"
	initUpToDateMeasureName          = "launchdarkly.relay.init.replays.up_to_date"
	initDeadlineSetErrorsMeasureName = "launchdarkly.relay.init.deadline.set_errors"

	// The status instruments, which report what the status endpoint reports. These carry no
	// environment attribute, so their cardinality does not grow with the number of environments
	// Relay serves. They are registered whenever OpenTelemetry is enabled.
	statusMeasureName                         = "launchdarkly.relay.status"
	envCountMeasureName                       = "launchdarkly.relay.environment.count"
	envStatusCountMeasureName                 = "launchdarkly.relay.environment.status.count"
	envConnStateCountMeasureName              = "launchdarkly.relay.environment.connection.state.count"
	envStoreStateCountMeasureName             = "launchdarkly.relay.environment.datastore.state.count"
	envExpiringKeyCountMeasureName            = "launchdarkly.relay.environment.expiring_key.count"
	envBigSegmentsUnavailableCountMeasureName = "launchdarkly.relay.environment.big_segments.unavailable.count"
	envBigSegmentsStaleCountMeasureName       = "launchdarkly.relay.environment.big_segments.stale.count"

	// The auto-configuration stream instruments. There is one such stream per process, so these
	// carry no environment attribute either. They are observed only in automatic configuration
	// mode.
	autoConfigStateMeasureName      = "launchdarkly.relay.autoconfig.state"
	autoConfigStateSinceMeasureName = "launchdarkly.relay.autoconfig.state.since"
	autoConfigLastErrorMeasureName  = "launchdarkly.relay.autoconfig.last_error"

	// The per-environment status instruments. Each of these says which environment the instruments
	// above counted, at a cardinality that grows with the number of environments, so they are
	// registered only when the operator asks for them.
	envStatusMeasureName            = "launchdarkly.relay.environment.status"
	envConnStateMeasureName         = "launchdarkly.relay.environment.connection.state"
	envConnStateSinceMeasureName    = "launchdarkly.relay.environment.connection.state.since"
	envConnLastErrorMeasureName     = "launchdarkly.relay.environment.connection.last_error"
	envStoreStateMeasureName        = "launchdarkly.relay.environment.datastore.state"
	envStoreStateSinceMeasureName   = "launchdarkly.relay.environment.datastore.state.since"
	envBigSegmentsAvailMeasureName  = "launchdarkly.relay.environment.big_segments.available"
	envBigSegmentsStaleMeasureName  = "launchdarkly.relay.environment.big_segments.stale"
	envBigSegmentsSyncedMeasureName = "launchdarkly.relay.environment.big_segments.last_synchronized"
	envExpiringKeyMeasureName       = "launchdarkly.relay.environment.expiring_keys"
	envInfoMeasureName              = "launchdarkly.relay.environment.info"
	envStoreInfoMeasureName         = "launchdarkly.relay.environment.datastore.info"

	defaultFlushInterval = time.Minute

	// notProvidedValue is the sentinel reported for an OTel attribute whose value is absent. It is
	// snake_case to match the other attribute values Relay reports, such as the auth results on
	// spans.
	//
	// OTel's own convention is to omit an absent attribute rather than fill one in. Relay fills one
	// in deliberately: the increment and decrement of http.server.active_requests must carry
	// identical attribute sets or the series never returns to zero, and Prometheus handles a label
	// that is present on only some series of a metric poorly.
	notProvidedValue = "not_provided"

	// usageNotProvidedValue is the sentinel for an absent value in the usage data Relay reports to
	// LaunchDarkly. That payload is a wire contract with a different consumer, so it keeps its own
	// spelling rather than following the OTel attribute value above.
	usageNotProvidedValue = "not-provided"

	BrowserPlatformCategory = "browser"
	MobilePlatformCategory  = "mobile"
	ServerPlatformCategory  = "server"
)

// EndpointType identifies the kind of Relay endpoint that served a request. It is reported on
// request-scoped metrics as the launchdarkly.relay.endpoint.type attribute, so that a metric covering all
// requests can still be broken down by the delivery mode the request belongs to.
type EndpointType string

const (
	// EndpointTypeStream is an SSE endpoint that holds the connection open.
	EndpointTypeStream EndpointType = "stream"

	// EndpointTypePoll is a request/response flag delivery endpoint.
	EndpointTypePoll EndpointType = "poll"

	// EndpointTypeEvents is an analytics or diagnostic event ingestion endpoint.
	EndpointTypeEvents EndpointType = "events"

	// EndpointTypeStatus is a Relay status endpoint. These are not associated with an SDK or an
	// LD environment.
	EndpointTypeStatus EndpointType = "status"

	// EndpointTypeGoals is the experimentation goals endpoint used by the JS SDK.
	EndpointTypeGoals EndpointType = "goals"

	// EndpointTypeNotProvided is used for requests that did not match any route Relay serves.
	EndpointTypeNotProvided EndpointType = notProvidedValue
)

// Attributes deliberately absent from these sets:
//
//   - the relay process identity is a resource attribute, service.instance.id (refer to
//     tracing.NewResource): it never varies within a process.
//   - instance.id, platform.category and sdk.wrapper were dropped. instance.id is per SDK instance, so
//     it made every request metric effectively per-client-process; the other two are largely implied by
//     http.route. All three are still reported in the usage data Relay sends to LaunchDarkly, which is
//     a separate sink with its own cardinality budget.
var (
	envNameAttrKey       = attribute.Key("launchdarkly.environment.name")    //nolint:gochecknoglobals
	applicationIDAttrKey = attribute.Key("launchdarkly.application.id")      //nolint:gochecknoglobals
	endpointTypeAttrKey  = attribute.Key("launchdarkly.relay.endpoint.type") //nolint:gochecknoglobals

	// Attribute keys for the omitted-objects instrument.
	objectKindAttrKey    = attribute.Key("launchdarkly.relay.object.kind")    //nolint:gochecknoglobals
	objectFailureAttrKey = attribute.Key("launchdarkly.relay.object.failure") //nolint:gochecknoglobals

	// Attribute keys for the initialization-delivery limiter instruments.
	initReasonAttrKey     = attribute.Key("launchdarkly.relay.init.reason")      //nolint:gochecknoglobals
	initTransportAttrKey  = attribute.Key("launchdarkly.relay.init.transport")   //nolint:gochecknoglobals
	initProtocolAttrKey   = attribute.Key("launchdarkly.relay.init.protocol")    //nolint:gochecknoglobals
	initOutcomeAttrKey    = attribute.Key("launchdarkly.relay.init.outcome")     //nolint:gochecknoglobals
	initCapEngagedAttrKey = attribute.Key("launchdarkly.relay.init.cap_engaged") //nolint:gochecknoglobals
	initAfterWaitAttrKey  = attribute.Key("launchdarkly.relay.init.after_wait")  //nolint:gochecknoglobals

	// Attribute keys for the status instruments. One key carries the state on every status
	// instrument that reports one; the instrument name says which field the state belongs to, the
	// way the Prometheus ecosystem spells this pattern.
	statusStateAttrKey = attribute.Key("launchdarkly.relay.state")        //nolint:gochecknoglobals
	errorKindAttrKey   = attribute.Key("launchdarkly.relay.error.kind")   //nolint:gochecknoglobals
	storePrefixAttrKey = attribute.Key("launchdarkly.relay.store.prefix") //nolint:gochecknoglobals

	// Environment and project identity. These are reported on the info instruments rather than on
	// every state series, which keeps the state series narrow and gives a query one place to join
	// against. The environment ID matters in automatic configuration mode, where the status
	// document is keyed by ID while these metrics report the display name.
	envIDAttrKey    = attribute.Key("launchdarkly.environment.id")  //nolint:gochecknoglobals
	envKeyAttrKey   = attribute.Key("launchdarkly.environment.key") //nolint:gochecknoglobals
	projKeyAttrKey  = attribute.Key("launchdarkly.project.key")     //nolint:gochecknoglobals
	projNameAttrKey = attribute.Key("launchdarkly.project.name")    //nolint:gochecknoglobals

	// Persistent store identity, from the semantic conventions where they define one.
	dbSystemAttrKey      = semconv.DBSystemNameKey     //nolint:gochecknoglobals
	dbCollectionAttrKey  = semconv.DBCollectionNameKey //nolint:gochecknoglobals
	serverAddressAttrKey = semconv.ServerAddressKey    //nolint:gochecknoglobals

	// OTEL HTTP semantic convention attribute keys (from semconv package)
	userAgentAttrKey           = semconv.UserAgentOriginalKey      //nolint:gochecknoglobals
	httpRouteAttrKey           = semconv.HTTPRouteKey              //nolint:gochecknoglobals
	httpResponseStatusAttrKey  = semconv.HTTPResponseStatusCodeKey //nolint:gochecknoglobals
	urlSchemeAttrKey           = semconv.URLSchemeKey              //nolint:gochecknoglobals
	networkProtoVersionAttrKey = semconv.NetworkProtocolVersionKey //nolint:gochecknoglobals
	errorTypeAttrKey           = semconv.ErrorTypeKey              //nolint:gochecknoglobals
)

// errorTypeOther is the semantic-convention value for an error that the instrumentation cannot
// classify further.
const errorTypeOther = "_OTHER"

// buildRequestAttributes creates an OTel attribute set for request metrics using semconv attribute names
// where applicable. Values from the RequestInfo are sanitized here, so callers pass it through as-is.
func buildRequestAttributes(baseKVs []attribute.KeyValue, ri RequestInfo) attribute.Set {
	attrs := make([]attribute.KeyValue, len(baseKVs), len(baseKVs)+6)
	copy(attrs, baseKVs)
	attrs = append(attrs, requestKVs(ri)...)
	return attribute.NewSet(attrs...)
}

// buildDurationAttributes creates an OTel attribute set for the http.server.request.duration histogram,
// including all semconv required/conditionally-required attributes.
func buildDurationAttributes(baseKVs []attribute.KeyValue, ri RequestInfo) attribute.Set {
	attrs := make([]attribute.KeyValue, len(baseKVs), len(baseKVs)+9)
	copy(attrs, baseKVs)
	attrs = append(attrs, requestKVs(ri)...)
	if ri.ProtocolVersion != "" {
		attrs = append(attrs, networkProtoVersionAttrKey.String(ri.ProtocolVersion))
	}
	if ri.StatusCode > 0 {
		attrs = append(attrs, httpResponseStatusAttrKey.Int(ri.StatusCode))
	}
	if ri.ErrorType != "" {
		attrs = append(attrs, errorTypeAttrKey.String(ri.ErrorType))
	}
	return attribute.NewSet(attrs...)
}

// requestKVs returns the attributes that every request-scoped metric carries. Keeping this at six,
// plus launchdarkly.environment.name from the environment, holds the common case within attribute.NewSet's
// fixed-size fast path, which only covers sets of ten or fewer.
func requestKVs(ri RequestInfo) []attribute.KeyValue {
	return []attribute.KeyValue{
		userAgentAttrKey.String(sanitizeVerbatimValue(ri.UserAgent)),
		httpRouteAttrKey.String(sanitizeRouteValue(ri.Route)),
		normalizeMethod(ri.Method),
		urlSchemeAttrKey.String(ri.URLScheme),
		applicationIDAttrKey.String(sanitizeVerbatimValue(ri.ApplicationID)),
		endpointTypeAttrKey.String(sanitizeVerbatimValue(string(ri.EndpointType))),
	}
}

// normalizeMethod maps a request method to http.request.method as the semantic convention defines it:
// the known methods as-is, and anything else, including a known method in the wrong case, as _OTHER.
// The method comes straight from the request line, and the status and not-found handlers record it
// without requiring credentials, so recording it verbatim would let any caller mint a series per
// method. On the cumulative instruments those series last until the process restarts.
//
// The convention also defines http.request.method_original for the value that was replaced. Relay
// does not record it, since doing so would bring back the unbounded values.
func normalizeMethod(method string) attribute.KeyValue {
	switch method {
	case http.MethodGet:
		return semconv.HTTPRequestMethodGet
	case http.MethodPost:
		return semconv.HTTPRequestMethodPost
	case http.MethodPut:
		return semconv.HTTPRequestMethodPut
	case http.MethodPatch:
		return semconv.HTTPRequestMethodPatch
	case http.MethodDelete:
		return semconv.HTTPRequestMethodDelete
	case http.MethodHead:
		return semconv.HTTPRequestMethodHead
	case http.MethodOptions:
		return semconv.HTTPRequestMethodOptions
	case http.MethodConnect:
		return semconv.HTTPRequestMethodConnect
	case http.MethodTrace:
		return semconv.HTTPRequestMethodTrace
	case "QUERY":
		return semconv.HTTPRequestMethodQuery
	default:
		return semconv.HTTPRequestMethodOther
	}
}

// sanitizeUsageTagValue sanitizes a value for the usage data Relay reports to LaunchDarkly. That payload
// has its own consumer and wire format, so it carries its own absent-value sentinel and replaces slashes
// with underscores.
func sanitizeUsageTagValue(v string) string {
	return sanitizeReplacingSlashes(v, usageNotProvidedValue)
}

// sanitizeReplacingSlashes replaces slashes with underscores and substitutes absent for a value that
// is empty once sanitized.
//
// Invalid UTF-8 is stripped via util.SanitizeUTF8, which matters more than it looks: a single bad byte
// fails the OTLP marshal for the entire export batch, and these series are cumulative, so exports keep
// failing until the process restarts. Header values are not restricted to ASCII, so an unauthenticated
// caller can supply one via the status and not-found handlers.
func sanitizeReplacingSlashes(v, absent string) string {
	v = util.SanitizeUTF8(strings.ReplaceAll(v, "/", "_"))
	if strings.TrimSpace(v) == "" {
		return absent
	}
	return v
}

// sanitizeVerbatimValue keeps a value as the client sent it, stripping only invalid UTF-8. Use it for
// attributes whose semantic convention defines them as the original value, such as
// user_agent.original.
//
// For user_agent.original, keeping the value verbatim lets the metric be joined with the attribute the
// tracing instrumentation records on the request span, but only for a request that carries no
// X-LaunchDarkly-User-Agent header. The metric takes that header when it is present, while the
// instrumentation always reads User-Agent, so for an SDK that sends both the two attributes differ.
//
// A value that ends up empty cannot be joined either. When the header is absent the instrumentation
// leaves the attribute off the span entirely. When it holds only whitespace, or only bytes that are not
// valid UTF-8, the span reports whatever survives sanitizing while the metric reports the sentinel.
// Neither shape identifies a client, so a join would have nothing to tell you.
func sanitizeVerbatimValue(v string) string {
	v = util.SanitizeUTF8(v)
	if strings.TrimSpace(v) == "" {
		return notProvidedValue
	}
	return v
}

// sanitizeRouteValue ensures route attribute values are valid. Empty values are replaced with the
// absent-value sentinel. Route templates come from the router rather than from request data, so they
// need no UTF-8 sanitizing.
func sanitizeRouteValue(v string) string {
	if strings.TrimSpace(v) == "" {
		return notProvidedValue
	}
	return v
}
