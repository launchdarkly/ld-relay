package registry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/launchdarkly/ld-relay/v9/internal/megastream/session"
	"github.com/launchdarkly/ld-relay/v9/internal/megastream/store"
	"github.com/launchdarkly/ld-relay/v9/internal/megastream/wire"
)

// Each configuration replaces the one before it, so the loop applies only the latest. A
// configuration that the loop never took leaves no trace.
func TestTheLoopTakesOnlyTheLatestConfiguration(t *testing.T) {
	f := newFixture(t)
	f.registry.SetDesired("sdk-env", want("sdk-old"))
	f.registry.SetDesired("sdk-env", want("sdk-new"))
	f.registry.takeDesired()
	f.registry.publish()

	assert.True(t, f.known("sdk-new"))
	assert.False(t, f.known("sdk-old"))
	select {
	case <-f.registry.changed:
	default:
		t.Fatal("the loop has no wake-up for the change")
	}
}

// A message that the store refuses does not reach the registry. Otherwise the registry would
// record a hydration that the store never started.
func TestAMessageTheStoreRefusesChangesNoState(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-viewA"))
	f.connect(wire.Welcome{})

	f.registry.deliver(wire.ServerIntent{
		T: wire.TypeServerIntent, Scope: "sdk-viewA", IntentCode: wire.IntentTransferFull,
	})
	f.registry.publish()
	assert.Len(t, f.refusals.take(), 1, "the intent omits its unfiltered declaration")
	assert.Equal(t, Presented, f.state("sdk-viewA"))
}

// The loop sleeps until reconcile has something new to do: a due retry, a lapsed expiry, or a
// failed send to try again. With none of these, it waits for an input.
func TestTheLoopWakesWhenReconcileHasWorkToDo(t *testing.T) {
	t.Run("nothing to do", func(t *testing.T) {
		f := newFixture(t)
		f.setDesired("sdk-env", want("sdk-viewA"))
		f.connect(wire.Welcome{})
		f.hydrate("sdk-viewA", "sel-1")
		assert.Zero(t, f.registry.nextDeadline())
	})

	t.Run("an expiry", func(t *testing.T) {
		f := newFixture(t)
		expires := f.now.Add(time.Hour)
		f.setDesired("sdk-env", []Desired{{Key: "sdk-old", Expires: expires}})
		assert.Equal(t, expires, f.registry.nextDeadline())
	})

	t.Run("a retry", func(t *testing.T) {
		f := newFixture(t)
		f.setDesired("sdk-env", want("sdk-viewA"))
		f.connect(wire.Welcome{})
		f.deliver(scopeError("sdk-viewA", wire.ErrorVerificationUnavailable))
		assert.Equal(t, f.now.Add(retryInitialDelay), f.registry.nextDeadline())

		f.deliver(session.Disconnected{})
		assert.Zero(t, f.registry.nextDeadline(), "the next hello presents it anyway")
	})

	t.Run("a failed send", func(t *testing.T) {
		f := newFixture(t)
		f.setDesired("sdk-env", want("sdk-viewA"))
		f.connect(wire.Welcome{})
		f.hydrate("sdk-viewA", "sel-1")
		f.setDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
		f.sender.err = errors.New("write failed")
		assert.Equal(t, added("mob-viewA"), f.reconcile())
		assert.Equal(t, f.now.Add(resendDelay), f.registry.nextDeadline())

		f.sender.err = nil
		assert.Equal(t, added("mob-viewA"), f.reconcile())
		assert.Zero(t, f.registry.nextDeadline())
	})
}

// The first send that fails ends the pass, because the connection is usually gone.
func TestAFailedSendEndsThePass(t *testing.T) {
	f := newFixture(t)
	f.setDesired("sdk-env", want("sdk-a"))
	f.connect(wire.Welcome{})
	f.hydrate("sdk-a", "sel-a")

	f.setDesired("sdk-env", want("sdk-b"))
	f.sender.err = errors.New("write failed")
	assert.Equal(t, removed("sdk-a"), f.reconcile(), "the registration waits for the withdrawal")
	assert.Equal(t, Unregistered, f.state("sdk-b"))

	f.sender.err = nil
	assert.Equal(t, append(removed("sdk-a"), added("sdk-b")...), f.reconcile())
}

// fakeSession feeds Run from a channel and records what Run sends. Run sends from its own
// goroutine, so the record has a lock.
type fakeSession struct {
	messages chan any
	mu       sync.Mutex
	sent     []sent
}

func (s *fakeSession) Messages() <-chan any { return s.messages }

func (s *fakeSession) Register(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sent{op: "add", key: key})
	return nil
}

func (s *fakeSession) Deregister(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sent{op: "remove", key: key})
	return nil
}

func (s *fakeSession) sends() []sent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sent(nil), s.sent...)
}

// A hello presents the latest configuration, even when the loop has not taken it yet.
func TestAHelloTakesTheLatestConfigurationFirst(t *testing.T) {
	f := newFixture(t)
	f.registry.SetDesired("sdk-env", want("sdk-viewA"))
	_, scopes := f.hello()
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-viewA"}}, scopes)
}

// Run takes the session's messages and configuration changes from other goroutines, and
// readers see what it publishes. It returns when the message channel closes.
func TestRunOwnsTheRegistry(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := New(logger, store.New(logger))
	sess := &fakeSession{messages: make(chan any)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(context.Background(), sess)
	}()

	registry.SetDesired("sdk-env", want("sdk-viewA"))
	hellos := make(chan []wire.HelloScope, 1)
	sess.messages <- session.HelloRequest{Answer: func(_ string, scopes []wire.HelloScope) {
		hellos <- scopes
	}}
	assert.Equal(t, []wire.HelloScope{{Key: "sdk-viewA"}}, <-hellos)

	sess.messages <- session.Connected{Welcome: wire.Welcome{}}
	sess.messages <- intent("sdk-viewA", false)
	sess.messages <- cursor("sdk-viewA", "sel-1")
	require.Eventually(t, func() bool {
		_, servable := registry.Servable("sdk-viewA")
		return servable
	}, time.Second, time.Millisecond)

	registry.SetDesired("sdk-env", want("sdk-viewA", "mob-viewA"))
	require.Eventually(t, func() bool {
		return assert.ObjectsAreEqual(added("mob-viewA"), sess.sends())
	}, time.Second, time.Millisecond)

	close(sess.messages)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after the message channel closed")
	}
}

// Run returns when its context ends.
func TestRunStopsWithItsContext(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := New(logger, store.New(logger))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(ctx, &fakeSession{messages: make(chan any)})
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}
