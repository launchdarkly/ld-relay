package relay

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/launchdarkly/ld-relay/v9/internal/credential"

	"github.com/launchdarkly/ld-relay/v9/config"
	c "github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/envfactory"
	"github.com/launchdarkly/ld-relay/v9/internal/relayenv"
	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type relayTestHelper struct {
	t     *testing.T
	relay *Relay
}

func (h relayTestHelper) awaitEnvironmentFor(envID c.EnvironmentID, duration time.Duration) relayenv.EnvContext {
	h.t.Helper()
	var e relayenv.EnvContext
	var err error
	require.Eventually(h.t, func() bool {
		e, err = h.relay.getEnvironment(envID)
		return err == nil
	}, duration, time.Millisecond*5)
	return e
}

func (h relayTestHelper) awaitEnvironment(envID c.EnvironmentID) relayenv.EnvContext {
	return h.awaitEnvironmentFor(envID, time.Second)
}

// awaitEnvironmentWithClient waits for the environment and for its SDK client to be installed. The
// environment can be found before its client is installed, and until then Relay answers SDK
// requests for it with a 503.
func (h relayTestHelper) awaitEnvironmentWithClient(envID c.EnvironmentID) relayenv.EnvContext {
	h.t.Helper()
	e := h.awaitEnvironment(envID)
	require.Eventually(h.t, func() bool { return e.GetClient() != nil }, time.Second, time.Millisecond*5,
		"timed out waiting for the environment's SDK client")
	return e
}

func (h relayTestHelper) shouldNotHaveEnvironment(envID c.EnvironmentID, timeout time.Duration) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		_, err := h.relay.getEnvironment(envID)
		return err != nil
	}, timeout, time.Millisecond*5)
}

func (h relayTestHelper) assertEnvLookup(env relayenv.EnvContext, expected envfactory.EnvironmentParams) {
	h.t.Helper()

	foundEnv, err := h.relay.getEnvironment(expected.EnvID)
	if assert.NoError(h.t, err) {
		assert.Equal(h.t, env, foundEnv)
	}

	foundEnv, err = h.relay.getEnvironment(expected.MobileKey)
	if assert.NoError(h.t, err) {
		assert.Equal(h.t, env, foundEnv)
	}

	foundEnv, err = h.relay.getEnvironment(expected.SDKKey)
	if assert.NoError(h.t, err) {
		assert.Equal(h.t, env, foundEnv)
	}

	h.assertSDKEndpointsAvailability(true, expected.SDKKey, expected.MobileKey, expected.EnvID)
}

func (h relayTestHelper) assertSDKEndpointsAvailability(
	shouldBeAvailable bool,
	sdkKey config.SDKKey,
	mobileKey config.MobileKey,
	envID config.EnvironmentID,
) {
	// Here we're making sure that all of the SDK endpoints are properly recognizing the appropriate
	// authorized credentials (if shouldBeAvailable is true) or rejecting unauthorized credentials (if
	// shouldBeAvailable is false). We're not checking the response body, just that we get the
	// appropriate HTTP status. These are tested more thoroughly in test suites like DoStreamEndpointsTests,
	// but we use this simpler test when we're dynamically changing what the credentials are.

	simpleUserJSON := []byte(`{"key":"userkey","kind":"user"}`)
	simpleUserBase64 := "eyJrZXkiOiJ1c2Vya2V5Iiwia2luZCI6InVzZXIifQ=="
	status200Or401, status200Or404 := 200, 200
	if !shouldBeAvailable {
		status200Or401 = 401
		status200Or404 = 404
	}
	if sdkKey.Defined() {
		h.assertEndpointStatus(status200Or401, "GET", "/all", sdkKey, nil)
		h.assertEndpointStatus(status200Or401, "GET", "/sdk/stream", sdkKey, nil)
		h.assertEndpointStatus(status200Or401, "GET", "/sdk/poll", sdkKey, nil)
		h.assertEndpointStatus(status200Or401, "GET", "/sdk/latest-all", sdkKey, nil)
		h.assertEndpointStatus(status200Or401, "GET", "/flags", sdkKey, nil)
		h.assertEndpointStatus(status200Or401, "REPORT", "/sdk/evalx/context", sdkKey, simpleUserJSON)
	}
	if mobileKey.Defined() {
		h.assertEndpointStatus(status200Or401, "GET", "/mping", mobileKey, nil)
		h.assertEndpointStatus(status200Or401, "GET", "/meval/"+simpleUserBase64, mobileKey, nil)
		h.assertEndpointStatus(status200Or401, "REPORT", "/meval", mobileKey, simpleUserJSON)
	}
	if envID.Defined() {
		h.assertEndpointStatus(status200Or404, "GET", "/ping/"+string(envID), nil, nil)
		h.assertEndpointStatus(status200Or404, "GET", "/eval/"+string(envID)+"/"+simpleUserBase64, nil, nil)
		h.assertEndpointStatus(status200Or404, "REPORT", "/eval/"+string(envID), nil, simpleUserJSON)
	}
}

func (h relayTestHelper) assertEndpointStatus(
	expectedStatus int,
	method, path string,
	authKey credential.SDKCredential,
	body []byte,
) {
	ctx, cancelFn := context.WithCancel(context.Background())
	defer cancelFn()
	headers := make(http.Header)
	var authValue string
	if authKey != nil {
		authValue = authKey.GetAuthorizationHeaderValue()
	}
	if authValue != "" {
		headers.Add("Authorization", authValue)
	}
	if body != nil {
		headers.Add("Content-Type", "application/json")
	}
	req := sharedtest.BuildRequest(method, path, body, headers).WithContext(ctx)
	status := sharedtest.CallHandlerAndAwaitStatus(h.t, h.relay, req, time.Second)
	require.Equal(h.t, expectedStatus, status, "expected status %d but got %d from %s %s with auth key %s",
		expectedStatus, status, method, path, authValue)
}

// designatedCredentials is the set of an environment's DESIGNATED credentials: its anchor SDK key,
// its primary mobile key and its environment ID.
//
// The helpers below compare against these rather than against GetCredentials, which reports the whole
// accepted set. An environment accepts several SDK keys at once -- a key inside its grace period is
// still accepted -- so GetCredentials is not a statement about which key is designated.
func designatedCredentials(env relayenv.EnvContext) map[credential.SDKCredential]struct{} {
	accepted := env.GetAcceptedKeys()
	var envID config.EnvironmentID
	for _, c := range env.GetCredentials() {
		if id, ok := c.(config.EnvironmentID); ok {
			envID = id
		}
	}
	return credentialsAsSet(envID, accepted.PrimaryMobile, accepted.Anchor)
}

func (h relayTestHelper) awaitCredentialsUpdated(env relayenv.EnvContext, expected envfactory.EnvironmentParams) {
	expectedCredentials := credentialsAsSet(expected.EnvID, expected.MobileKey, expected.SDKKey)
	isChanged := func() bool {
		return reflect.DeepEqual(designatedCredentials(env), expectedCredentials)
	}
	require.Eventually(h.t, isChanged, time.Second, time.Millisecond*5)
	h.assertEnvLookup(env, expected)
}

func assertEnvProps(t *testing.T, expected envfactory.EnvironmentParams, env relayenv.EnvContext) {
	assert.Equal(t, credentialsAsSet(expected.EnvID, expected.MobileKey, expected.SDKKey),
		designatedCredentials(env))
	assert.Equal(t, expected.Identifiers, env.GetIdentifiers())
	assert.Equal(t, expected.Identifiers.ProjName+" "+expected.Identifiers.EnvName,
		env.GetIdentifiers().GetDisplayName())
}

func credentialsAsSet(cs ...credential.SDKCredential) map[credential.SDKCredential]struct{} {
	ret := make(map[credential.SDKCredential]struct{}, len(cs))
	for _, c := range cs {
		ret[c] = struct{}{}
	}
	return ret
}
