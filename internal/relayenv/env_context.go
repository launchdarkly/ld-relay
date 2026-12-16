package relayenv

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/launchdarkly/ld-relay/v9/internal/credential"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/metrics"

	"golang.org/x/sync/singleflight"

	"github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/bigsegments"
	"github.com/launchdarkly/ld-relay/v9/internal/events"
	"github.com/launchdarkly/ld-relay/v9/internal/sdks"
	"github.com/launchdarkly/ld-relay/v9/internal/streams"

	ldeval "github.com/launchdarkly/go-server-sdk-evaluation/v3"
)

// EnvContext is the interface for all Relay operations that are specific to one configured LD environment.
//
// The EnvContext is normally associated with an LDClient instance from the Go SDK, and allows direct access
// to the DataStore that is used by the SDK client. However, these are created asynchronously since the client
// connection may take a while, so it is possible for the client and store references to be nil if initialization
// is not yet complete.
type EnvContext interface {
	io.Closer

	// GetIdentifiers returns information about the environment and project names and keys.
	GetIdentifiers() EnvIdentifiers

	// SetIdentifiers updates the environment and project names and keys.
	SetIdentifiers(EnvIdentifiers)

	// ReconcileCredentials updates the environment's accepted credentials to match newSet. Calls are
	// serialized. The method owns the order of operations: add, re-anchor, remove. Adding first
	// registers the incoming keys' mappings, the re-anchor then re-keys the client, and removals come
	// last so that the outgoing anchor keeps authenticating downstream traffic until then.
	//
	// An environment accepts many SDK keys but talks to LaunchDarkly with exactly one of them, the
	// anchor. Re-anchoring moves that designation to a different accepted key. It no longer builds a
	// replacement client, which is what it meant before: the existing client is re-keyed in place, so
	// the environment keeps its data store rather than refilling a new one. What remains to be moved
	// is everything that does not follow the client's key on its own -- the big segment synchronizer,
	// which bakes its key in at construction, the event dispatcher, and the usage metrics publisher --
	// plus the rotator's own record of which key is the anchor.
	//
	// It does not move the environment's upstream connection. LDRelayApplySDKKey changes the
	// credential future requests carry, and a stream that is already open keeps the previous key
	// until it reconnects. During a graceful rotation that matters: the outgoing key is kept alive
	// for its grace period precisely so it stays usable, and a healthy stream can outlast that
	// window, so Relay may go on consuming flag data on the deprecated key well after reporting the
	// rotation applied.
	//
	// newSet is assumed well-formed, because envfactory.BuildAcceptedSet validated it.
	ReconcileCredentials(newSet credential.AcceptedSet)

	// GetAnchorKey returns the anchor SDK key, which owns the environment's upstream connection. Use
	// it where exactly the anchor is required, rather than the full set GetCredentials returns.
	GetAnchorKey() config.SDKKey

	// GetMobileKey returns the primary mobile key. GetCredentials can return several accepted mobile
	// keys in an unspecified order, so use this where one mobile key is required.
	GetMobileKey() config.MobileKey

	// GetAcceptedKeys returns a consistent snapshot of the full accepted set, grouped by kind.
	GetAcceptedKeys() credential.AcceptedKeySet

	// GetCredentials returns every credential the environment currently accepts, including keys that
	// carry a future expiry. Use GetAnchorKey or GetMobileKey for the designated ones.
	GetCredentials() []credential.SDKCredential

	// GetDeprecatedCredentials returns all deprecated and not-yet-removed credentials for the environment.
	GetDeprecatedCredentials() []credential.SDKCredential

	// GetClient returns the SDK client instance for this environment. This is nil if initialization is not yet
	// complete. Rather than providing the full client object, we use the simpler sdks.LDClientContext which
	// includes only the operations Relay needs to do.
	GetClient() sdks.LDClientContext

	// GetView returns the view of this environment's flags and segments. It is never nil. Until the
	// environment has data, the view is not initialized and holds no items.
	GetView() dataview.View

	// GetEvaluator returns an instance of the evaluation engine for evaluating feature flags in this environment.
	// This is nil if initialization is not yet complete.
	GetEvaluator() ldeval.Evaluator

	// GetBigSegmentStore returns the big segment data store instance for this environment. If a big
	// segment store is not configured this returns nil.
	GetBigSegmentStore() bigsegments.BigSegmentStore

	// GetLogger returns a *slog.Logger that is specific to this environment.
	GetLogger() *slog.Logger

	// GetStreamHandlerV1 returns the HTTP handler for the specified kind of stream requests and credential for this
	// environment. If there is none, it returns a handler for a 404 status (not nil).
	//
	// This supports the legacy V1 delivery protocol.
	GetStreamHandlerV1(streams.StreamProvider, credential.SDKCredential) http.Handler

	// GetStreamHandlerV2 returns the HTTP handler for the specified kind of stream requests and credential for this
	// environment. If there is none, it returns a handler for a 404 status (not nil).
	//
	// This supports the modern V2 delivery protocol.
	GetStreamHandlerV2(streams.StreamProvider, credential.SDKCredential) http.Handler

	// GetPollingFlightGroup returns the singleflight group that the polling endpoints use to
	// deduplicate concurrent requests whose response payloads would be identical. The group is
	// scoped to this environment, so callers only need to key on the endpoint and any request
	// parameters that change the payload.
	GetPollingFlightGroup() *singleflight.Group

	// GetEventDispatcher returns the object that proxies events for this environment.
	GetEventDispatcher() *events.EventDispatcher

	// GetJSClientContext returns the JSClientContext that is used for browser endpoints.
	GetJSClientContext() JSClientContext

	// GetMetricsEnv returns the EnvironmentManager for OpenTelemetry metrics operations related to this
	// environment, or nil if metrics are not configured.
	GetMetricsEnv() *metrics.EnvironmentManager

	// GetMetricsManager returns the top-level object that controls all of our metrics exporter activity.
	GetMetricsManager() *metrics.Manager

	// GetTTL returns the configured cache TTL for PHP SDK endpoints for this environment.
	GetTTL() time.Duration

	// SetTTL changes the configured cache TTL for PHP SDK endpoints for this environment.
	SetTTL(time.Duration)

	// GetInitError returns an error if initialization has failed, or nil otherwise. An
	// ld.ErrInitializationFailed is returned only until the SDK client receives data.
	GetInitError() error

	// IsSecureMode returns true if client-side evaluation requests for this environment must have a valid
	// secure mode hash.
	IsSecureMode() bool

	// SetSecureMode changes the secure mode setting.
	SetSecureMode(bool)

	// GetCreationTime returns the time that this EnvContext was created.
	GetCreationTime() time.Time

	// GetDataStoreInfo returns information about the environment's data store.
	GetDataStoreInfo() sdks.DataStoreEnvironmentInfo

	// FlushMetricsEvents is used in testing to ensure that metrics events are delivered promptly.
	FlushMetricsEvents()
}

// EnvIdentifiers contains environment and project name and key properties.
//
// When running in Relay Proxy Enterprise's auto-configuration mode, EnvKey, EnvName, ProjKey, and ProjName are
// copied from the LaunchDarkly dashboard settings. Otherwise, those are all blank and ConfiguredName is set in
// the local configuration.
type EnvIdentifiers struct {
	// EnvKey is the environment key (normally a lowercase string like "production").
	EnvKey string

	// EnvName is the environment name (normally a title-cased string like "Production").
	EnvName string

	// ProjKey is the project key (normally a lowercase string like "my-application").
	ProjKey string

	// ProjName is the project name (normally a title-cased string like "My Application").
	ProjName string

	// ConfiguredName is a human-readable unique name for this environment, if the user specified one. When
	// using a local configuration, this is always set; in auto-configuration mode, it is always empty (but
	// EnvIdentifiers.GetDisplayName() will compute one).
	ConfiguredName string
}

// GetDisplayName returns a human-readable unique name for this environment. If none was set in the
// configuration, it computes one in the format "ProjName EnvName".
func (ei EnvIdentifiers) GetDisplayName() string {
	if ei.ConfiguredName == "" {
		return fmt.Sprintf("%s %s", ei.ProjName, ei.EnvName)
	}
	return ei.ConfiguredName
}

// GetEnvironmentID is a helper for extracting the EnvironmentID, if any, from the set of credentials.
func GetEnvironmentID(env EnvContext) config.EnvironmentID {
	for _, c := range env.GetCredentials() {
		if e, ok := c.(config.EnvironmentID); ok {
			return e
		}
	}
	return ""
}
