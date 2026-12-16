package registry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/launchdarkly/ld-relay/v9/internal/megastream/session"
	"github.com/launchdarkly/ld-relay/v9/internal/megastream/store"
	"github.com/launchdarkly/ld-relay/v9/internal/megastream/wire"
	"github.com/launchdarkly/ld-relay/v9/internal/retry"
)

const base = "payload-1"

// sent is one message a fake sender received.
type sent struct {
	op  string
	key string
}

// fakeSender records what the registry sends, and fails a send when told to.
type fakeSender struct {
	sent []sent
	err  error
}

func (f *fakeSender) Register(_ context.Context, key string) error {
	return f.record(sent{op: "add", key: key})
}

func (f *fakeSender) Deregister(_ context.Context, key string) error {
	return f.record(sent{op: "remove", key: key})
}

func (f *fakeSender) record(s sent) error {
	f.sent = append(f.sent, s)
	return f.err
}

// take returns what was sent since the last call.
func (f *fakeSender) take() []sent {
	out := f.sent
	f.sent = nil
	return out
}

// fixture is a registry over a real store, with a clock the test moves and no jitter.
type fixture struct {
	t        *testing.T
	now      time.Time
	objects  *store.Store
	registry *Registry
	sender   *fakeSender
	refusals *refusalRecorder
}

// refusalRecorder is a log handler that records each message the store refused. A message
// that the store refuses is a fault in the test's input, so the fixture fails the test.
type refusalRecorder struct {
	refused []string
}

func (h *refusalRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *refusalRecorder) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "the MegaStream store refused a message" {
		h.refused = append(h.refused, record.Message)
	}
	return nil
}

func (h *refusalRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *refusalRecorder) WithGroup(string) slog.Handler { return h }

func (h *refusalRecorder) take() []string {
	out := h.refused
	h.refused = nil
	return out
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fixture{
		t:        t,
		now:      time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC),
		objects:  store.New(logger),
		sender:   &fakeSender{},
		refusals: &refusalRecorder{},
	}
	f.registry = New(slog.New(f.refusals), f.objects,
		WithClock(func() time.Time { return f.now }),
		WithRetryOptions(retry.WithJitter(func(time.Duration) time.Duration { return 0 })))
	return f
}

// The fixture's methods each do what one pass of Run does for one input: take the input, and
// publish the snapshot that Servable and Statuses read. Only reconcile also reconciles, so a
// test sees each send that an input causes.

// deliver gives messages to the registry the way Run does.
func (f *fixture) deliver(msgs ...any) {
	f.t.Helper()
	for _, msg := range msgs {
		f.registry.deliver(msg)
	}
	f.registry.publish()
	require.Empty(f.t, f.refusals.take(), "the store refused a message")
}

// setDesired posts a configuration and lets the loop take it.
func (f *fixture) setDesired(root string, wanted []Desired) {
	f.registry.SetDesired(root, wanted)
	f.registry.takeDesired()
	f.registry.publish()
}

func (f *fixture) reconcile() []sent {
	f.registry.reconcile(context.Background(), f.sender)
	f.registry.publish()
	return f.sender.take()
}

// hello delivers the session's request for a handshake and returns the registry's answer.
func (f *fixture) hello() (string, []wire.HelloScope) {
	f.t.Helper()
	var root string
	var scopes []wire.HelloScope
	answered := false
	f.deliver(session.HelloRequest{Answer: func(r string, s []wire.HelloScope) {
		root, scopes, answered = r, s, true
	}})
	require.True(f.t, answered, "the registry did not answer the hello request")
	return root, scopes
}

// connect runs a handshake: the session asks for the hello, then reports the connection.
func (f *fixture) connect(welcome wire.Welcome) []wire.HelloScope {
	f.t.Helper()
	_, scopes := f.hello()
	f.deliver(session.Connected{Welcome: welcome})
	return scopes
}

// hydrate opens an unfiltered scope and gives it its first cursor.
func (f *fixture) hydrate(scope, selector string) {
	f.t.Helper()
	f.deliver(intent(scope, false), cursor(scope, selector))
}

func (f *fixture) state(key string) State {
	f.t.Helper()
	for _, status := range f.registry.Statuses() {
		if status.Key == key {
			return status.State
		}
	}
	f.t.Fatalf("no status for %s", key)
	return 0
}

func (f *fixture) known(key string) bool {
	for _, status := range f.registry.Statuses() {
		if status.Key == key {
			return true
		}
	}
	return false
}

func intent(scope string, filtered bool) wire.ServerIntent {
	unfiltered := !filtered
	return wire.ServerIntent{
		T: wire.TypeServerIntent, Scope: scope,
		IntentCode: wire.IntentTransferFull, Unfiltered: &unfiltered,
	}
}

func cursor(scope, selector string) wire.PayloadTransferred {
	return wire.PayloadTransferred{
		T: wire.TypePayloadTransferred, Scope: scope, State: selector, Version: 1,
	}
}

func scopeError(scope, code string) wire.ErrorMessage {
	return wire.ErrorMessage{T: wire.TypeError, Scope: scope, Code: code}
}

func flag(key string) store.ObjectID {
	return store.ObjectID{Kind: store.KindFlag, Key: key}
}

func want(keys ...string) []Desired {
	out := make([]Desired, len(keys))
	for i, key := range keys {
		out[i] = Desired{Key: key}
	}
	return out
}

func added(keys ...string) []sent {
	out := make([]sent, len(keys))
	for i, key := range keys {
		out[i] = sent{op: "add", key: key}
	}
	return out
}

func removed(keys ...string) []sent {
	out := make([]sent, len(keys))
	for i, key := range keys {
		out[i] = sent{op: "remove", key: key}
	}
	return out
}

// The handshake names the root and every wanted credential, each with the selector the store
// may offer. The root is not a scope unless configuration also wants it as one.
func TestHelloPresentsEveryWantedCredentialWithItsSelector(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.deliver(session.Disconnected{})

	root, scopes := f.hello()
	assert.Equal(t, "sdk-env", root)
	assert.Equal(t, []wire.HelloScope{
		{Key: "sdk-viewA", State: "sel-1"},
		{Key: "mob-viewA"},
	}, scopes, "a credential already served comes first")
}

// Answering a hello presents what it names. An attempt that fails before it connects takes
// the presentation back, so the next attempt presents the credential again.
func TestAHelloPresentsWhatItNamesUntilItsAttemptFails(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))

	f.hello()
	assert.Equal(t, Presented, f.state("sdk-viewA"))
	f.deliver(session.Disconnected{})
	assert.Equal(t, Unregistered, f.state("sdk-viewA"))

	f.connect(wire.Welcome{})
	assert.Equal(t, Presented, f.state("sdk-viewA"))
	assert.Empty(t, f.reconcile(), "a presented credential is not registered a second time")
}

// A credential that appears after the handshake is registered on the live session. The spike
// registered credentials only in the handshake.
func TestACredentialAddedMidSessionIsRegistered(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	assert.Empty(t, f.reconcile())

	f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	assert.Equal(t, added("mob-viewA"), f.reconcile())
	assert.Equal(t, Presented, f.state("mob-viewA"))
	assert.Empty(t, f.reconcile(), "a credential awaiting its answer is not registered again")

	f.hydrate("mob-viewA", "sel-2")
	_, servable := f.registry.Servable("mob-viewA")
	assert.True(t, servable)
}

// Nothing is sent while disconnected. The next handshake carries the whole desired set.
func TestNothingIsSentWhileDisconnected(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	assert.Empty(t, f.reconcile())

	f.connect(wire.Welcome{})
	f.deliver(session.Disconnected{})
	f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	assert.Empty(t, f.reconcile())

	scopes := f.connect(wire.Welcome{})
	assert.Equal(t, []wire.HelloScope{{Key: "mob-viewA"}, {Key: "sdk-viewA"}}, scopes)
}

// A send that fails is retried by the next reconcile, without any recovery of its own.
func TestAFailedRegistrationIsRetried(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")

	f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	f.sender.err = errors.New("write failed")
	assert.Equal(t, added("mob-viewA"), f.reconcile())
	assert.Equal(t, Unregistered, f.state("mob-viewA"))

	f.sender.err = nil
	assert.Equal(t, added("mob-viewA"), f.reconcile())
	assert.Equal(t, Presented, f.state("mob-viewA"))
}

// A credential configuration drops is withdrawn and forgotten, and the store discards its
// membership and selector with it.
func TestACredentialNoLongerWantedIsWithdrawn(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.hydrate("mob-viewA", "sel-2")

	f.setDesired("sdk-env", want("sdk-viewA"))
	_, servable := f.registry.Servable("mob-viewA")
	assert.False(t, servable, "a credential stops being served once it is not wanted")

	assert.Equal(t, removed("mob-viewA"), f.reconcile())
	assert.False(t, f.known("mob-viewA"))
	assert.NotContains(t, f.objects.Scopes(), "mob-viewA")
	assert.Empty(t, f.reconcile())
}

// A withdrawal waits for the server to answer the presentation. Withdrawing earlier would
// race the answer, and a stale answer could then be applied to a later registration.
func TestAWithdrawalWaitsForTheAnswer(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})

	f.setDesired("sdk-env", nil)
	assert.Empty(t, f.reconcile(), "the presentation is unanswered")

	f.deliver(intent("sdk-viewA", false))
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
}

// A credential that is not on the wire needs no withdrawal.
func TestACredentialOffTheWireIsForgottenWithoutASend(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.deliver(session.Disconnected{})

	f.setDesired("sdk-env", nil)
	assert.Empty(t, f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
	assert.NotContains(t, f.objects.Scopes(), "sdk-viewA")
}

// A failed withdrawal is retried, and the credential is forgotten only once it is sent.
func TestAFailedWithdrawalIsRetried(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")

	f.setDesired("sdk-env", nil)
	f.sender.err = errors.New("write failed")
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	assert.True(t, f.known("sdk-viewA"))

	f.sender.err = nil
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
}

// A deprecated credential is withdrawn when its expiry passes, whatever the message order.
func TestAnExpiredCredentialIsWithdrawn(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", []Desired{
		{Key: "sdk-new"},
		{Key: "sdk-old", Expires: f.now.Add(time.Hour)},
	})
	f.connect(wire.Welcome{})
	f.hydrate("sdk-new", "sel-1")
	f.hydrate("sdk-old", "sel-2")
	assert.Empty(t, f.reconcile())

	f.now = f.now.Add(time.Hour)
	_, servable := f.registry.Servable("sdk-old")
	assert.False(t, servable)
	assert.Equal(t, removed("sdk-old"), f.reconcile())
	assert.False(t, f.known("sdk-old"))
}

// A rejection destroys the registration: the store discards the membership and the selector,
// the credential stops being served, and it is presented again after the extended backoff.
func TestARejectedCredentialIsDiscardedAndRetriedSlowly(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.deliver(intent("sdk-viewA", true), wire.Ref{
		T: wire.TypeRef, Scope: "sdk-viewA", Kind: store.KindFlag, Key: "f1",
	}, cursor("sdk-viewA", "sel-1"))

	f.deliver(scopeError("sdk-viewA", wire.ErrorScopeRevoked))
	assert.Equal(t, Rejected, f.state("sdk-viewA"))
	_, servable := f.registry.Servable("sdk-viewA")
	assert.False(t, servable)
	assert.Empty(t, f.objects.ScopesFor(flag("f1")), "the membership is discarded")
	_, hasSelector := f.objects.State("sdk-viewA")
	assert.False(t, hasSelector)

	f.now = f.now.Add(retryExtendedInitialDelay - time.Second)
	assert.Empty(t, f.reconcile())
	f.now = f.now.Add(time.Second)
	assert.Equal(t, added("sdk-viewA"), f.reconcile())

	// Each further rejection doubles the wait.
	f.deliver(scopeError("sdk-viewA", wire.ErrorInvalidKey))
	f.now = f.now.Add(2*retryExtendedInitialDelay - time.Second)
	assert.Empty(t, f.reconcile())
	f.now = f.now.Add(time.Second)
	assert.Equal(t, added("sdk-viewA"), f.reconcile())
}

// A refusal keeps the membership, so the credential's SDKs are still served, and discards the
// selector, so the next registration is a full transfer. An outage is retried quickly.
func TestARefusedCredentialKeepsServingAndIsRetried(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.deliver(intent("sdk-viewA", true), wire.Ref{
		T: wire.TypeRef, Scope: "sdk-viewA", Kind: store.KindFlag, Key: "f1",
	}, cursor("sdk-viewA", "sel-1"))

	f.deliver(scopeError("sdk-viewA", wire.ErrorVerificationUnavailable))
	assert.Equal(t, Refused, f.state("sdk-viewA"))
	_, servable := f.registry.Servable("sdk-viewA")
	assert.True(t, servable)
	assert.Equal(t, []string{"sdk-viewA"}, f.objects.ScopesFor(flag("f1")))
	_, hasSelector := f.objects.State("sdk-viewA")
	assert.False(t, hasSelector)

	f.now = f.now.Add(retryInitialDelay - time.Second)
	assert.Empty(t, f.reconcile())
	f.now = f.now.Add(time.Second)
	assert.Equal(t, added("sdk-viewA"), f.reconcile())

	// A cursor ends the failure, so the next refusal starts the curve again.
	f.hydrate("sdk-viewA", "sel-2")
	f.deliver(scopeError("sdk-viewA", wire.ErrorVerificationUnavailable))
	f.now = f.now.Add(retryInitialDelay)
	assert.Equal(t, added("sdk-viewA"), f.reconcile())
}

// A refused credential that configuration drops is withdrawn, which releases its retained
// membership.
func TestARefusedCredentialNoLongerWantedIsWithdrawn(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.deliver(scopeError("sdk-viewA", wire.ErrorScopeRateLimit))

	f.setDesired("sdk-env", nil)
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
}

// An unrecognized code is informational. Guessing that it destroys the scope would
// over-evict.
func TestAnUnrecognizedScopeErrorChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")

	f.deliver(scopeError("sdk-viewA", "some-future-code"))
	assert.Equal(t, Synced, f.state("sdk-viewA"))
	_, hasSelector := f.objects.State("sdk-viewA")
	assert.True(t, hasSelector)
}

// A scope error with no defined effect still answers a presentation. The credential is
// refused, so it frees its slot and is retried.
func TestAnErrorWithNoDefinedEffectAnswersAPresentation(t *testing.T) {
	for _, code := range []string{wire.ErrorInternal, "some-future-code"} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})

			f.deliver(scopeError("sdk-viewA", code))
			assert.Equal(t, Refused, f.state("sdk-viewA"))
			f.now = f.now.Add(retryExtendedInitialDelay)
			assert.Equal(t, added("sdk-viewA"), f.reconcile())
		})
	}
}

// An error read as the answer can be stale, from an earlier registration of the credential.
// The true answer then follows as a full transfer, which opens the scope. A resume after the
// error is ignored, because the error discarded the selector it would resume from.
func TestOnlyAFullTransferFollowsAnErrorThatAnsweredAPresentation(t *testing.T) {
	for _, code := range []string{wire.ErrorVerificationUnavailable, wire.ErrorInvalidKey} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.deliver(scopeError("sdk-viewA", code))
			before := f.state("sdk-viewA")

			resume := intent("sdk-viewA", true)
			resume.IntentCode = wire.IntentTransferChanges
			f.deliver(resume)
			assert.Equal(t, before, f.state("sdk-viewA"), "a resume is ignored")

			f.hydrate("sdk-viewA", "sel-1")
			assert.Equal(t, Synced, f.state("sdk-viewA"))
			_, servable := f.registry.Servable("sdk-viewA")
			assert.True(t, servable)
		})
	}
}

// A rejection can be a stale error, so the server can still open the presentation with a full
// transfer. A rejected credential that configuration drops is withdrawn rather than forgotten,
// or the server would keep a registration that the registry ignores. Without a connection there
// is no presentation, so the credential is forgotten.
func TestADroppedRejectedCredentialIsWithdrawn(t *testing.T) {
	t.Run("connected", func(t *testing.T) {
		f := newFixture(t)
		f.setDesired("sdk-env", want("sdk-viewA"))
		f.connect(wire.Welcome{})
		f.deliver(scopeError("sdk-viewA", wire.ErrorInvalidKey))

		f.setDesired("sdk-env", nil)
		assert.Equal(t, removed("sdk-viewA"), f.reconcile())
		assert.False(t, f.known("sdk-viewA"))
	})

	t.Run("disconnected", func(t *testing.T) {
		f := newFixture(t)
		f.setDesired("sdk-env", want("sdk-viewA"))
		f.connect(wire.Welcome{})
		f.deliver(scopeError("sdk-viewA", wire.ErrorInvalidKey), session.Disconnected{})

		f.setDesired("sdk-env", nil)
		assert.Empty(t, f.reconcile())
		assert.False(t, f.known("sdk-viewA"))
	})
}

// An error frees the slot of a credential it answers, so a waiting credential can register at
// once. When the error was stale, the server registers both and refuses the extra one with
// scope-limit, which keeps the bound. The registry then agrees with the server.
func TestTheServerKeepsTheBoundAfterAStaleError(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 2})
	f.hydrate("sdk-a", "sel-a")
	f.setDesired("sdk-env", want("sdk-a", "sdk-b"))
	assert.Equal(t, added("sdk-b"), f.reconcile())
	f.setDesired("sdk-env", want("sdk-a", "sdk-b", "sdk-c"))
	assert.Empty(t, f.reconcile(), "the bound is full")

	f.deliver(scopeError("sdk-b", wire.ErrorInvalidKey))
	assert.Equal(t, added("sdk-c"), f.reconcile())

	f.hydrate("sdk-b", "sel-b")
	f.deliver(scopeError("sdk-c", wire.ErrorScopeLimit))

	assert.Equal(t, Synced, f.state("sdk-a"))
	assert.Equal(t, Synced, f.state("sdk-b"))
	assert.Equal(t, Refused, f.state("sdk-c"))
	assert.Empty(t, f.reconcile(), "the bound is full again")
}

// A scope-tagged message for a credential that is not presented is ignored.
func TestMessagesForACredentialNotPresentedAreIgnored(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.deliver(session.Disconnected{})

	f.registry.apply(intent("sdk-viewA", false))
	f.registry.apply(cursor("sdk-viewA", "sel-2"))
	f.registry.apply(scopeError("sdk-viewA", wire.ErrorInvalidKey))
	f.registry.publish()
	assert.Equal(t, Unregistered, f.state("sdk-viewA"))
	_, servable := f.registry.Servable("sdk-viewA")
	assert.True(t, servable)
}

// A disconnect is bounded staleness, so a served credential stays served through it.
func TestADisconnectKeepsServability(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", []Desired{{Key: "mob-viewA", Kind: KindMobile}})
	f.connect(wire.Welcome{})
	_, servable := f.registry.Servable("mob-viewA")
	assert.False(t, servable, "nothing is served before the first cursor")
	f.hydrate("mob-viewA", "sel-1")

	f.deliver(session.Disconnected{})
	kind, servable := f.registry.Servable("mob-viewA")
	assert.True(t, servable)
	assert.Equal(t, KindMobile, kind)
}

// The root's revocation is the destruction signal for the scope that shares its credential.
func TestTheRootsRevocationDestroysItsScope(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-env", "sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-env", "sel-1")
	f.hydrate("sdk-viewA", "sel-2")

	f.deliver(wire.Goodbye{T: wire.TypeGoodbye, Code: wire.GoodbyeRootRevoked})
	assert.Equal(t, Rejected, f.state("sdk-env"))
	assert.NotContains(t, f.objects.Scopes(), "sdk-env")
	_, servable := f.registry.Servable("sdk-env")
	assert.False(t, servable)
	_, servable = f.registry.Servable("sdk-viewA")
	assert.True(t, servable, "a sibling scope is untouched")
}

// The root cannot change during a session. A revocation applies to the root the hello named,
// even after configuration has moved to a new root, as in a key rotation.
func TestTheRootsRevocationAppliesToTheRootTheHelloNamed(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-old", want("sdk-old", "sdk-new"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-old", "sel-1")
	f.hydrate("sdk-new", "sel-2")

	f.setDesired("sdk-new", []Desired{{Key: "sdk-old", Expires: f.now.Add(time.Minute)}, {Key: "sdk-new"}})
	f.deliver(wire.Goodbye{T: wire.TypeGoodbye, Code: wire.GoodbyeRootRevoked})
	assert.Equal(t, Rejected, f.state("sdk-old"))
	assert.Equal(t, Synced, f.state("sdk-new"))
	_, servable := f.registry.Servable("sdk-new")
	assert.True(t, servable, "the new root's scope is untouched")
	assert.Contains(t, f.objects.Scopes(), "sdk-new")
}

// A served credential that is refused keeps its slot until its retry is due. Otherwise a
// credential that was never served takes the slot, and the served one stays frozen.
func TestARefusedServedCredentialKeepsItsSlot(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 1})
	f.hydrate("sdk-a", "sel-1")
	f.deliver(session.Disconnected{})

	f.setDesired("sdk-env", want("sdk-a", "sdk-b"))
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-a", State: "sel-1"}}, f.connect(wire.Welcome{MaxScopes: 1}))
	f.deliver(scopeError("sdk-a", wire.ErrorVerificationUnavailable))
	assert.Empty(t, f.reconcile(), "the refused credential keeps its slot")

	f.now = f.now.Add(retryInitialDelay)
	assert.Equal(t, added("sdk-a"), f.reconcile())
}

// With more credentials than the advertised bound, the handshake presents those already
// served first, then the rest in key order, so the choice is stable across connections.
func TestHelloHonorsTheAdvertisedScopeBound(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-c"))
	f.connect(wire.Welcome{MaxScopes: 2})
	f.hydrate("sdk-c", "sel-1")
	f.deliver(session.Disconnected{})

	f.setDesired("sdk-env", want("sdk-a", "sdk-b", "sdk-c"))
	_, scopes := f.hello()
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-c", State: "sel-1"}, {Key: "sdk-a"}}, scopes)
	assert.Equal(t, Unregistered, f.state("sdk-b"), "a credential the bound leaves out is not presented")
}

// Each welcome replaces the advertised bound. A welcome without one removes it, so the
// credentials that an earlier bound left out register on the new session.
func TestAWelcomeWithoutABoundRemovesTheBound(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 1})
	f.deliver(session.Disconnected{})

	f.setDesired("sdk-env", want("sdk-a", "sdk-b"))
	_, scopes := f.hello()
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-a"}}, scopes, "the hello still uses the last bound")
	f.deliver(session.Connected{Welcome: wire.Welcome{}})
	assert.Equal(t, added("sdk-b"), f.reconcile())
}

// A registration on the live session respects the bound too. A withdrawal frees its slot in
// the same reconcile: the server processes the relay's messages in order, so it sees the
// removal before the registration that takes the slot.
func TestRegistrationsRespectTheScopeBound(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 2})
	f.hydrate("sdk-a", "sel-1")

	f.setDesired("sdk-env", want("sdk-a", "sdk-b", "sdk-c"))
	assert.Equal(t, added("sdk-b"), f.reconcile())
	assert.Empty(t, f.reconcile(), "the bound is full")

	f.setDesired("sdk-env", want("sdk-b", "sdk-c"))
	f.hydrate("sdk-b", "sel-2")
	assert.Equal(t, append(removed("sdk-a"), added("sdk-c")...), f.reconcile())
}

// Configuration can drop a credential after the hello names it and before the connection is
// applied. The server may hold the presentation and resume it from the selector the hello
// offered, so the registry keeps the credential and its store state, and withdraws it once
// the server answers.
func TestACredentialDroppedBeforeItsConnectionIsAppliedIsWithdrawn(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.deliver(session.Disconnected{})

	_, scopes := f.hello()
	require.Equal(t, []wire.HelloScope{{Key: "sdk-viewA", State: "sel-1"}}, scopes)

	f.setDesired("sdk-env", nil)
	assert.Empty(t, f.reconcile(), "nothing is on the wire before the connection is applied")
	assert.True(t, f.known("sdk-viewA"), "the hello named it")

	f.deliver(session.Connected{Welcome: wire.Welcome{}})
	assert.Equal(t, Presented, f.state("sdk-viewA"))
	_, servable := f.registry.Servable("sdk-viewA")
	assert.False(t, servable)
	assert.Empty(t, f.reconcile(), "the presentation is unanswered")

	unfiltered := true
	f.deliver(wire.ServerIntent{
		T: wire.TypeServerIntent, Scope: "sdk-viewA",
		IntentCode: wire.IntentTransferChanges, Unfiltered: &unfiltered,
	})
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
	assert.NotContains(t, f.objects.Scopes(), "sdk-viewA")
}

// A credential that a hello named, and that configuration then dropped, is forgotten once the
// attempt fails, because nothing holds it any more.
func TestADroppedCredentialIsForgottenWhenTheAttemptThatNamedItFails(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.hello()
	f.setDesired("sdk-env", nil)
	assert.Empty(t, f.reconcile())
	assert.True(t, f.known("sdk-viewA"), "the attempt may still connect")

	f.deliver(session.Disconnected{})
	assert.Empty(t, f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
}

// A presentation that configuration dropped holds its slot until the server answers it, so a
// replacement waits for the withdrawal.
func TestAnUnansweredDroppedPresentationHoldsItsSlot(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 1})

	f.setDesired("sdk-env", want("sdk-b"))
	assert.Empty(t, f.reconcile(), "sdk-a still holds the only slot")

	f.deliver(intent("sdk-a", false))
	assert.Equal(t, append(removed("sdk-a"), added("sdk-b")...), f.reconcile())
}

// Configuration can want a credential again after its withdrawal is sent. The server has
// dropped the registration, so the registry registers the credential again with a full
// transfer and serves none of the withdrawn data meanwhile.
func TestACredentialWantedAgainAfterItsWithdrawalIsRegisteredAgain(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")

	f.setDesired("sdk-env", nil)
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	f.setDesired("sdk-env", want("sdk-viewA"))

	assert.Equal(t, Unregistered, f.state("sdk-viewA"))
	assert.NotContains(t, f.objects.Scopes(), "sdk-viewA")
	_, servable := f.registry.Servable("sdk-viewA")
	assert.False(t, servable, "the withdrawn data is gone")

	assert.Equal(t, added("sdk-viewA"), f.reconcile())
}

// Between a hello and its connection, the registry sends nothing. A registration would have
// no connection to go to, and a withdrawal would race the answer to the hello.
func TestNothingIsSentBetweenAHelloAndItsConnection(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")
	f.deliver(session.Disconnected{})

	_, scopes := f.hello()
	require.Equal(t, []wire.HelloScope{{Key: "sdk-viewA", State: "sel-1"}}, scopes)
	f.setDesired("sdk-env", want("sdk-viewB"))
	assert.Empty(t, f.reconcile(), "the new connection is not applied")
	assert.True(t, f.known("sdk-viewA"), "the hello named it")

	f.deliver(session.Connected{Welcome: wire.Welcome{}})
	unfiltered := true
	f.deliver(wire.ServerIntent{
		T: wire.TypeServerIntent, Scope: "sdk-viewA",
		IntentCode: wire.IntentTransferChanges, Unfiltered: &unfiltered,
	})
	assert.Equal(t, append(removed("sdk-viewA"), added("sdk-viewB")...), f.reconcile())
	assert.False(t, f.known("sdk-viewA"))
}

// The hello request arrives after everything the old connection said, so a refusal or a
// rejection there decides what the next hello offers. A selector the error discarded is not
// offered, and the server answers with a full transfer that the store accepts.
func TestTheNextHelloReflectsTheOldConnectionsLastErrors(t *testing.T) {
	for _, code := range []string{wire.ErrorVerificationUnavailable, wire.ErrorScopeRevoked} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.hydrate("sdk-viewA", "sel-1")

			f.deliver(scopeError("sdk-viewA", code), session.Disconnected{})
			_, scopes := f.hello()
			assert.Equal(t, []wire.HelloScope{{Key: "sdk-viewA"}}, scopes,
				"the discarded selector is not offered")

			f.deliver(session.Connected{Welcome: wire.Welcome{}})
			f.hydrate("sdk-viewA", "sel-2")
			_, servable := f.registry.Servable("sdk-viewA")
			assert.True(t, servable)
		})
	}
}

// A connection can end while Reconcile sends on it. The session opens no new connection until
// this goroutine answers the next hello request, so the send fails rather than reaching the
// next connection, and the next hello presents the credential instead.
func TestARegistrationInterruptedByADisconnectIsPresentedByTheNextHello(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{MaxScopes: 2})
	f.hydrate("sdk-a", "sel-a")

	f.setDesired("sdk-env", want("sdk-a", "sdk-b", "sdk-c"))
	f.sender.err = session.ErrNotConnected
	assert.Equal(t, added("sdk-b"), f.reconcile())
	f.sender.err = nil
	assert.Equal(t, Unregistered, f.state("sdk-b"))

	f.deliver(session.Disconnected{})
	_, scopes := f.hello()
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-a", State: "sel-a"}, {Key: "sdk-b"}}, scopes,
		"the next hello fills the bound")
	f.deliver(session.Connected{Welcome: wire.Welcome{MaxScopes: 2}})
	assert.Empty(t, f.reconcile(), "the bound is full, so nothing more is registered")
	assert.Equal(t, Unregistered, f.state("sdk-c"))
}

// A withdrawal that a disconnect interrupts is not on the wire, so the record stays. When
// configuration wants the credential again before the next hello, that hello resumes it from
// its selector.
func TestAWithdrawalInterruptedByADisconnectLeavesTheCredentialToTheNextHello(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-viewA", "sel-1")

	f.setDesired("sdk-env", nil)
	f.sender.err = session.ErrNotConnected
	assert.Equal(t, removed("sdk-viewA"), f.reconcile())
	f.sender.err = nil
	assert.True(t, f.known("sdk-viewA"), "the withdrawal is not on the wire")

	f.setDesired("sdk-env", want("sdk-viewA"))
	f.deliver(session.Disconnected{})
	_, scopes := f.hello()
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-viewA", State: "sel-1"}}, scopes)

	f.deliver(session.Connected{Welcome: wire.Welcome{}})
	unfiltered := true
	f.deliver(wire.ServerIntent{
		T: wire.TypeServerIntent, Scope: "sdk-viewA",
		IntentCode: wire.IntentTransferChanges, Unfiltered: &unfiltered,
	}, cursor("sdk-viewA", "sel-2"))
	_, servable := f.registry.Servable("sdk-viewA")
	assert.True(t, servable)
	assert.Empty(t, f.reconcile())
}

// Traffic for a credential is admitted by where the credential stands. A held scope takes
// everything, a presentation awaiting its answer takes only the two possible answers, a
// refused credential takes only an error, and anything else takes nothing.
func TestOnlyTrafficForAPresentedCredentialIsAdmitted(t *testing.T) {
	unfiltered := true
	messages := map[string]func(scope string) any{
		"server-intent": func(scope string) any {
			return wire.ServerIntent{T: wire.TypeServerIntent, Scope: scope, IntentCode: wire.IntentTransferFull, Unfiltered: &unfiltered}
		},
		"resume server-intent": func(scope string) any {
			return wire.ServerIntent{T: wire.TypeServerIntent, Scope: scope, IntentCode: wire.IntentTransferChanges, Unfiltered: &unfiltered}
		},
		"error": func(scope string) any { return scopeError(scope, wire.ErrorInvalidKey) },
		"ref": func(scope string) any {
			return wire.Ref{T: wire.TypeRef, Scope: scope, Kind: store.KindFlag, Key: "f1"}
		},
		"ref-delete": func(scope string) any {
			return wire.RefDelete{T: wire.TypeRefDelete, Scope: scope, Kind: store.KindFlag, Key: "f1"}
		},
		"ref-batch":           func(scope string) any { return wire.RefBatch{T: wire.TypeRefBatch, Scope: scope} },
		"payload-transferred": func(scope string) any { return cursor(scope, "sel-9") },
	}
	cases := []struct {
		name   string
		setup  func(f *fixture)
		admits []string
	}{
		{"never presented", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-env"))
			f.connect(wire.Welcome{})
		}, nil},
		{"presented, awaiting its answer", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
		}, []string{"server-intent", "resume server-intent", "error"}},
		{"hydrating", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.deliver(intent("sdk-viewA", false))
		}, []string{"server-intent", "resume server-intent", "error", "ref", "ref-delete", "ref-batch", "payload-transferred"}},
		{"synced", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.hydrate("sdk-viewA", "sel-1")
		}, []string{"server-intent", "resume server-intent", "error", "ref", "ref-delete", "ref-batch", "payload-transferred"}},
		{"refused", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.deliver(scopeError("sdk-viewA", wire.ErrorVerificationUnavailable))
		}, []string{"server-intent", "error"}},
		{"rejected", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.deliver(scopeError("sdk-viewA", wire.ErrorInvalidKey))
		}, []string{"server-intent"}},
		{"off the wire after a disconnect", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.hydrate("sdk-viewA", "sel-1")
			f.deliver(session.Disconnected{})
		}, nil},
		{"withdrawn", func(f *fixture) {
			f.setDesired("sdk-env", want("sdk-viewA"))
			f.connect(wire.Welcome{})
			f.hydrate("sdk-viewA", "sel-1")
			f.setDesired("sdk-env", nil)
			require.Equal(t, removed("sdk-viewA"), f.reconcile())
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			for name, build := range messages {
				want := false
				for _, admitted := range tc.admits {
					want = want || admitted == name
				}
				assert.Equal(t, want, f.registry.admits(build("sdk-viewA")), name)
			}
		})
	}
}

// Messages that name no scope are always admitted: base content, the session's own events,
// and untagged errors.
func TestUntaggedTrafficIsAlwaysAdmitted(t *testing.T) {
	f := newFixture(t)
	for _, msg := range []any{
		wire.PutObject{T: wire.TypePutObject, Kind: store.KindFlag, Key: "f1"},
		wire.DeleteObject{T: wire.TypeDeleteObject, Kind: store.KindFlag, Key: "f1"},
		wire.ErrorMessage{T: wire.TypeError, Code: wire.ErrorInternal},
		wire.Goodbye{T: wire.TypeGoodbye, Code: wire.GoodbyeDraining},
		session.Connected{},
		session.Disconnected{},
		session.HelloRequest{Answer: func(string, []wire.HelloScope) {}},
	} {
		assert.True(t, f.registry.admits(msg), "%T", msg)
	}
}

// A stray hydration for a credential the relay never presented builds no store scope.
func TestAStrayHydrationBuildsNothing(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-env"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-env", "sel-1")

	f.deliver(intent("sdk-stray", true),
		wire.Ref{T: wire.TypeRef, Scope: "sdk-stray", Kind: store.KindFlag, Key: "f1"},
		cursor("sdk-stray", "sel-2"))
	assert.NotContains(t, f.objects.Scopes(), "sdk-stray")
	assert.False(t, f.known("sdk-stray"))
}
