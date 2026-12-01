package streams

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/launchdarkly/ld-relay/v9/internal/basictypes"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"

	helpers "github.com/launchdarkly/go-test-helpers/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamProviderServerSideFlagsOnly(t *testing.T) {
	validCredential := testSDKKey
	invalidCredential1 := testMobileKey
	invalidCredential2 := testEnvID

	withStreamProvider := func(t *testing.T, maxConnTime time.Duration, action func(StreamProvider)) {
		sp := NewStreamProvider(basictypes.ServerSideFlagsOnlyStream, maxConnTime, 0)
		require.NotNil(t, sp)
		defer sp.Close()
		action(sp)
	}

	t.Run("constructor", func(t *testing.T) {
		maxConnTime := time.Hour
		withStreamProvider(t, maxConnTime, func(sp StreamProvider) {
			require.IsType(t, &serverSideFlagsOnlyStreamProvider{}, sp)
			verifyServerProperties(t, sp.(*serverSideFlagsOnlyStreamProvider).fdv1Server, maxConnTime)
			verifyServerProperties(t, sp.(*serverSideFlagsOnlyStreamProvider).fdv2Server, maxConnTime)
		})
	})

	t.Run("Handler", func(t *testing.T) {
		withStreamProvider(t, 0, func(sp StreamProvider) {
			assert.NotNil(t, sp.HandlerV1(validCredential))
			assert.Nil(t, sp.HandlerV1(invalidCredential1))
			assert.Nil(t, sp.HandlerV1(invalidCredential2))
		})
	})

	t.Run("Register", func(t *testing.T) {
		store := makeMockStore(nil, nil)
		withStreamProvider(t, 0, func(sp StreamProvider) {
			assert.Nil(t, sp.RegisterV1(invalidCredential1, store, slog.Default()))
			assert.Nil(t, sp.RegisterV1(invalidCredential2, store, slog.Default()))

			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()
			require.IsType(t, &serverSideFlagsOnlyEnvStreamProvider{}, esp)
		})
	})

	t.Run("initial event", func(t *testing.T) {
		store := makeMockStore([]ldmodel.FeatureFlag{testFlag1, testFlag2}, []ldmodel.Segment{testSegment1})
		allData := append(append([]dataview.Item{}, store.flags...), store.segments...)

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			verifyHandlerInitialEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(allData, noOmit))
		})
	})

	t.Run("initial event - omits deleted items", func(t *testing.T) {
		testFlag1Deleted := testFlag1
		testFlag1Deleted.Deleted = true
		store := makeMockStore([]ldmodel.FeatureFlag{testFlag1Deleted, testFlag2}, []ldmodel.Segment{testSegment1})
		storeWithoutDeleted := makeMockStore([]ldmodel.FeatureFlag{testFlag2}, []ldmodel.Segment{testSegment1})
		allDataWithoutDeleted := append(append([]dataview.Item{}, storeWithoutDeleted.flags...), storeWithoutDeleted.segments...)
		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			verifyHandlerInitialEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(allDataWithoutDeleted, noOmit))
		})
	})

	t.Run("initial event - store not initialized", func(t *testing.T) {
		store := makeMockStore([]ldmodel.FeatureFlag{testFlag1, testFlag2}, []ldmodel.Segment{testSegment1})
		store.initialized = false

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			verifyHandlerInitialEvent(t, sp, validCredential, nil)
		})
	})

	t.Run("initial event - store error", func(t *testing.T) {
		store := newMockView()
		store.setupSnapshotFn(func() (dataview.Snapshot, error) {
			return dataview.Snapshot{}, fakeError
		})

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			verifyHandlerEndsStream(t, sp, validCredential)
		})
	})

	t.Run("SetBasis", func(t *testing.T) {
		store := makeMockStore(nil, nil)

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			changeSet, err := subsystems.NewChangeSetBuilder().
				Start(subsystems.ServerIntent{
					Payload: subsystems.Payload{
						ID:     "state",
						Target: 1,
						Code:   subsystems.IntentTransferFull,
						Reason: "cant-catchup",
					},
				}).
				AddPut(subsystems.FlagKind, testFlag1.Key, 1, testFlag1JSON).
				AddPut(subsystems.SegmentKind, testSegment1.Key, 1, testSegment1JSON).
				Finish(subsystems.NewSelector("state", 1))
			require.NoError(t, err)

			newData := []dataview.Item{flagItem(testFlag1), segmentItem(testSegment1)}

			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(toUpdate(changeSet)) },
				MakeServerSideFlagsOnlyPutEvent(newData, noOmit),
			)
		})
	})

	t.Run("update with an item that cannot be encoded omits the item", func(t *testing.T) {
		store := newMockView()

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			update := dataview.Update{
				Intent:   dataview.IntentChanges,
				Selector: dataview.Selector{State: "state", Version: 2},
				Changes: []dataview.Item{
					{Kind: dataview.KindFlag, Key: "bad", Version: 1, Object: badObject{}},
					flagItem(testFlag1),
				},
			}
			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(update) },
				mustPatch(MakeServerSideFlagsOnlyPatchEvent(flagItem(testFlag1), noOmit)),
			)
			assert.Equal(t, []string{"bad:encode"}, store.Omitted())
		})
	})

	t.Run("ApplyDelta", func(t *testing.T) {
		store := makeMockStore(nil, nil)

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			changeSetBuilder := subsystems.NewChangeSetBuilder()
			flagChangeSet, err := changeSetBuilder.
				Start(subsystems.ServerIntent{
					Payload: subsystems.Payload{
						ID:     "state",
						Target: 1,
						Code:   subsystems.IntentTransferChanges,
						Reason: "stale",
					},
				}).
				AddPut(subsystems.FlagKind, testFlag1.Key, 1, testFlag1JSON).
				Finish(subsystems.NewSelector("state", 1))
			require.NoError(t, err)

			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(toUpdate(flagChangeSet)) },
				mustPatch(MakeServerSideFlagsOnlyPatchEvent(flagItem(testFlag1), noOmit)),
			)

			assert.NoError(t, changeSetBuilder.ExpectChanges())

			segmentChangeSet, err := changeSetBuilder.
				AddPut(subsystems.SegmentKind, testSegment1.Key, 1, testSegment1JSON).
				Finish(subsystems.NewSelector("state", 2))
			require.NoError(t, err)

			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(toUpdate(segmentChangeSet)) },
				nil,
			)

			assert.NoError(t, changeSetBuilder.ExpectChanges())

			deleteFlagChangeSet, err := changeSetBuilder.
				AddDelete(subsystems.FlagKind, testFlag1.Key, 2).
				Finish(subsystems.NewSelector("state", 3))
			require.NoError(t, err)
			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(toUpdate(deleteFlagChangeSet)) },
				MakeServerSideFlagsOnlyDeleteEvent(testFlag1.Key, 2),
			)

			assert.NoError(t, changeSetBuilder.ExpectChanges())

			deleteSegmentChangeSet, err := changeSetBuilder.
				AddDelete(subsystems.SegmentKind, testSegment1.Key, 2).
				Finish(subsystems.NewSelector("state", 4))
			require.NoError(t, err)

			verifyHandlerUpdateEvent(t, sp, validCredential, MakeServerSideFlagsOnlyPutEvent(nil, noOmit),
				func() { esp.Apply(toUpdate(deleteSegmentChangeSet)) },
				nil,
			)
		})
	})

	t.Run("Heartbeat", func(t *testing.T) {
		store := makeMockStore(nil, nil)

		withStreamProvider(t, 0, func(sp StreamProvider) {
			esp := sp.RegisterV1(validCredential, store, slog.Default())
			require.NotNil(t, esp)
			defer esp.Close()

			verifyHandlerHeartbeat(t, sp, esp, validCredential)
		})
	})
}

func TestFlagsOnlyReplayWithContextStopsWhenSubscriberCancels(t *testing.T) {
	// A subscriber that disconnects mid-replay cancels the request context. The producer must
	// stop sending promptly instead of blocking forever on a send that nobody will receive.
	// This mirrors the equivalent test for serverSideEnvStreamRepository.
	snapshotReturned := make(chan struct{}, 1)
	store := newMockView()
	store.setupSnapshotFn(func() (dataview.Snapshot, error) {
		defer func() { snapshotReturned <- struct{}{} }()
		return dataview.Snapshot{Flags: []dataview.Item{flagItem(testFlag1)}}, nil
	})
	repo := &serverSideFlagsOnlyEnvStreamRepository{view: store, logger: slog.Default()}

	ctx, cancel := context.WithCancel(context.Background())
	eventCh := repo.ReplayWithContext(ctx, "", "")

	// Wait until the producer has computed the event and is parked on its (unbuffered, unread)
	// send, then cancel without ever consuming it.
	<-snapshotReturned
	time.Sleep(50 * time.Millisecond)
	cancel()

	// Let the producer observe cancellation while no receiver exists: its select then has only
	// the ctx.Done case ready, so it must exit without delivering anything. Only then attach a
	// receiver. Asserting closed-with-no-event on the first receive is what makes this test fail
	// against a producer that ignores the context -- such a producer would be rescued by the
	// receive, deliver its event, and only then close the channel.
	time.Sleep(50 * time.Millisecond)
	_, ok, closed := helpers.TryReceive(eventCh, time.Second)
	require.False(t, ok, "producer delivered an event after cancellation")
	require.True(t, closed, "producer did not stop after context cancellation (channel never closed)")
}

func TestServerSideFlagsOnlyReplayHandlesStoreThatBecomesUninitialized(t *testing.T) {
	// replay checks IsInitialized before it starts the producer, and getReplayEvent's flight
	// checks it again. A store that reports initialized for the first check and uninitialized for
	// the second makes the flight return a nil result. Without a guard, the type assertion on that
	// nil panics and takes down the connection's goroutine. The replay must instead send no event
	// and close the channel, which is the same outcome as an uninitialized store.
	var calls atomic.Int32
	store := newMockView()
	store.setupIsInitializedFn(func() bool {
		return calls.Add(1) == 1
	})
	store.setupSnapshotFn(func() (dataview.Snapshot, error) {
		t.Error("snapshot must not run once the store reports uninitialized")
		return dataview.Snapshot{}, nil
	})
	repo := &serverSideFlagsOnlyEnvStreamRepository{view: store, logger: slog.Default()}

	eventCh := repo.ReplayWithContext(context.Background(), "", "")

	_, ok, closed := helpers.TryReceive(eventCh, time.Second)
	assert.False(t, ok, "replay delivered an event even though the store was uninitialized")
	assert.True(t, closed, "replay did not close the channel")
}
