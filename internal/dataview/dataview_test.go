package dataview

import (
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest"
	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest/testclient"

	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoreimpl"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	testFlag    = ldbuilders.NewFlagBuilder("flag1").Version(3).On(true).Build()
	testSegment = ldbuilders.NewSegmentBuilder("segment1").Version(5).Included("user1").Build()
)

func flagJSON(flag ldmodel.FeatureFlag) []byte {
	w := jwriter.NewWriter()
	ldmodel.MarshalFeatureFlagToJSONWriter(flag, &w)
	return w.Bytes()
}

func segmentJSON(segment ldmodel.Segment) []byte {
	w := jwriter.NewWriter()
	ldmodel.MarshalSegmentToJSONWriter(segment, &w)
	return w.Bytes()
}

// storeWith returns an SDK store holding the test flag, the test segment, and the entry the SDK
// keeps for a deleted flag.
func storeWith() *testclient.FakeStore {
	flag, segment := testFlag, testSegment
	return testclient.NewFakeStore([]ldstoretypes.Collection{
		{Kind: ldstoreimpl.Features(), Items: []ldstoretypes.KeyedItemDescriptor{
			{Key: flag.Key, Item: ldstoretypes.ItemDescriptor{Version: flag.Version, Item: &flag}},
			{Key: "gone", Item: ldstoretypes.ItemDescriptor{Version: 9, Item: nil}},
		}},
		{Kind: ldstoreimpl.Segments(), Items: []ldstoretypes.KeyedItemDescriptor{
			{Key: segment.Key, Item: ldstoretypes.ItemDescriptor{Version: segment.Version, Item: &segment}},
		}},
	})
}

func viewOf(store subsystems.ReadOnlyDataStore) View {
	return FromSDKStore(func() subsystems.ReadOnlyDataStore { return store }, slog.Default())
}

func TestSelectorIsDefinedOnlyWithAState(t *testing.T) {
	assert.False(t, Selector{}.Defined())
	assert.False(t, Selector{Version: 3}.Defined())
	assert.True(t, Selector{State: "s", Version: 0}.Defined())
}

func TestJSONObjectParsesOnFirstUseAndKeepsTheResult(t *testing.T) {
	raw := flagJSON(testFlag)
	object := NewJSONObject(KindFlag, raw)
	assert.Equal(t, raw, object.Bytes())

	first, err := object.Item()
	require.NoError(t, err)
	second, err := object.Item()
	require.NoError(t, err)
	assert.Same(t, first, second, "the parsed model is kept")
	assert.Equal(t, "flag1", first.(*ldmodel.FeatureFlag).Key)

	segment, err := NewJSONObject(KindSegment, segmentJSON(testSegment)).Item()
	require.NoError(t, err)
	assert.Equal(t, []string{"user1"}, segment.(*ldmodel.Segment).Included)
}

func TestJSONObjectOfAnUnknownKindHasNoModel(t *testing.T) {
	object := NewJSONObject("config", []byte(`{"key":"c"}`))
	model, err := object.Item()
	assert.NoError(t, err)
	assert.Nil(t, model)
	assert.Equal(t, []byte(`{"key":"c"}`), object.Bytes(), "the JSON is still served")
}

func TestJSONObjectThatDoesNotParseReturnsAnError(t *testing.T) {
	_, err := NewJSONObject(KindFlag, []byte(`{"key":`)).Item()
	assert.Error(t, err)
}

func TestModelObjectSerializesTheModel(t *testing.T) {
	flag := testFlag
	object := mustModelObject(t, &flag)
	assert.JSONEq(t, string(flagJSON(testFlag)), string(object.Bytes()))
	model, err := object.Item()
	require.NoError(t, err)
	assert.Same(t, &flag, model)
}

func TestWriteJSONWritesTheSameJSONAsBytes(t *testing.T) {
	flag, segment := testFlag, testSegment
	for name, object := range map[string]Object{
		"source JSON":   NewJSONObject(KindFlag, flagJSON(testFlag)),
		"flag model":    mustModelObject(t, &flag),
		"segment model": mustModelObject(t, &segment),
	} {
		t.Run(name, func(t *testing.T) {
			w := jwriter.NewWriter()
			WriteJSON(&w, object)
			require.NoError(t, w.Error())
			assert.Equal(t, string(object.Bytes()), string(w.Bytes()))
		})
	}
}

func TestItemReturnsItsModelByKind(t *testing.T) {
	flag, segment := testFlag, testSegment
	flagItem := Item{Kind: KindFlag, Key: flag.Key, Object: mustModelObject(t, &flag)}
	segmentItem := Item{Kind: KindSegment, Key: segment.Key, Object: mustModelObject(t, &segment)}

	parsedFlag, err := flagItem.Flag()
	require.NoError(t, err)
	assert.Equal(t, "flag1", parsedFlag.Key)
	notSegment, err := flagItem.Segment()
	require.NoError(t, err)
	assert.Nil(t, notSegment)

	parsedSegment, err := segmentItem.Segment()
	require.NoError(t, err)
	assert.Equal(t, "segment1", parsedSegment.Key)

	deleted, err := Item{Kind: KindFlag, Key: "gone", Deleted: true}.Flag()
	require.NoError(t, err)
	assert.Nil(t, deleted)

	_, err = Item{Kind: KindFlag, Key: "bad", Object: NewJSONObject(KindFlag, []byte(`[`))}.Flag()
	assert.ErrorContains(t, err, `flag "bad"`)
}

func TestSDKViewWithNoStoreIsEmptyAndNotInitialized(t *testing.T) {
	view := FromSDKStore(func() subsystems.ReadOnlyDataStore { return nil }, slog.Default())
	assert.False(t, view.Initialized())

	snapshot, err := view.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, Snapshot{}, snapshot)

	_, found, err := view.Get(KindFlag, "flag1")
	require.NoError(t, err)
	assert.False(t, found)

	all, err := view.All(KindFlag)
	require.NoError(t, err)
	assert.Empty(t, all)
}

func TestSDKViewFollowsTheStoreItIsGiven(t *testing.T) {
	var store subsystems.ReadOnlyDataStore
	view := FromSDKStore(func() subsystems.ReadOnlyDataStore { return store }, slog.Default())
	assert.False(t, view.Initialized())

	store = storeWith()
	assert.True(t, view.Initialized(), "the view reads the store that exists now")
}

func TestSDKViewSnapshotHasTheSelectorAndEveryItem(t *testing.T) {
	snapshot, err := viewOf(storeWith()).Snapshot()
	require.NoError(t, err)

	assert.Equal(t, Selector{State: "initial-state", Version: 1}, snapshot.Selector)

	require.Len(t, snapshot.Flags, 1, "a deleted flag is not in the snapshot")
	flag := snapshot.Flags[0]
	assert.Equal(t, KindFlag, flag.Kind)
	assert.Equal(t, "flag1", flag.Key)
	assert.Equal(t, 3, flag.Version)
	assert.False(t, flag.Deleted)
	assert.JSONEq(t, string(flagJSON(testFlag)), string(flag.Object.Bytes()))

	require.Len(t, snapshot.Segments, 1)
	assert.Equal(t, KindSegment, snapshot.Segments[0].Kind)
	assert.Equal(t, 5, snapshot.Segments[0].Version)
}

// noSelectorStore is a store that cannot name its state, as a persistent store cannot.
type noSelectorStore struct{ *testclient.FakeStore }

func (s noSelectorStore) Snapshot() (map[ldstoretypes.DataKind][]ldstoretypes.KeyedItemDescriptor, subsystems.Selector, error) {
	data, _, err := s.FakeStore.Snapshot()
	return data, subsystems.NoSelector(), err
}

func TestSDKViewSnapshotKeepsAnUndefinedSelectorUndefined(t *testing.T) {
	snapshot, err := viewOf(noSelectorStore{storeWith()}).Snapshot()
	require.NoError(t, err)
	assert.False(t, snapshot.Selector.Defined())
}

// sdkMemoryStore is the SDK's own in-memory store, which keeps an entry for a deleted object.
type sdkMemoryStore struct{ subsystems.DataStore }

func (sdkMemoryStore) Snapshot() (map[ldstoretypes.DataKind][]ldstoretypes.KeyedItemDescriptor, subsystems.Selector, error) {
	return nil, subsystems.NoSelector(), nil
}

func TestSDKViewGetFindsOnlyObjectsThatExist(t *testing.T) {
	store := sharedtest.NewInMemoryStore()
	_, err := sharedtest.UpsertFlag(store, testFlag)
	require.NoError(t, err)
	_, err = store.Upsert(ldstoreimpl.Features(), "gone", sharedtest.DeletedItem(9))
	require.NoError(t, err)
	view := viewOf(sdkMemoryStore{store})

	item, found, err := view.Get(KindFlag, "flag1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, 3, item.Version)
	flag, err := item.Flag()
	require.NoError(t, err)
	assert.Equal(t, "flag1", flag.Key)

	_, found, err = view.Get(KindFlag, "gone")
	require.NoError(t, err)
	assert.False(t, found, "a deleted flag is not in the view")

	_, found, err = view.Get(KindFlag, "never")
	require.NoError(t, err)
	assert.False(t, found)

	_, found, err = view.Get("config", "c")
	require.NoError(t, err)
	assert.False(t, found, "the SDK store holds no other kinds")
}

func TestSDKViewAllReturnsTheObjectsOfOneKind(t *testing.T) {
	view := viewOf(storeWith())

	flags, err := view.All(KindFlag)
	require.NoError(t, err)
	require.Len(t, flags, 1, "a deleted flag is not returned")
	assert.Equal(t, "flag1", flags[0].Key)

	segments, err := view.All(KindSegment)
	require.NoError(t, err)
	require.Len(t, segments, 1)
	assert.Equal(t, "segment1", segments[0].Key)

	other, err := view.All("config")
	require.NoError(t, err)
	assert.Empty(t, other)
}

type failingStore struct{ subsystems.ReadOnlyDataStore }

var errStore = errors.New("store failed")

func (failingStore) Get(ldstoretypes.DataKind, string) (ldstoretypes.ItemDescriptor, error) {
	return ldstoretypes.ItemDescriptor{}, errStore
}

func (failingStore) GetAll(ldstoretypes.DataKind) ([]ldstoretypes.KeyedItemDescriptor, error) {
	return nil, errStore
}

func (failingStore) Snapshot() (map[ldstoretypes.DataKind][]ldstoretypes.KeyedItemDescriptor, subsystems.Selector, error) {
	return nil, subsystems.NoSelector(), errStore
}

func TestSDKViewReturnsStoreErrors(t *testing.T) {
	view := viewOf(failingStore{})
	_, err := view.Snapshot()
	assert.ErrorIs(t, err, errStore)
	_, _, err = view.Get(KindFlag, "flag1")
	assert.ErrorIs(t, err, errStore)
	_, err = view.All(KindFlag)
	assert.ErrorIs(t, err, errStore)
}

// mustChangeSet builds a change set with a put of the test flag and a delete of a segment.
func mustChangeSet(t *testing.T, intent subsystems.IntentCode, selector subsystems.Selector) *subsystems.ChangeSet {
	t.Helper()
	builder := subsystems.NewChangeSetBuilder()
	builder.Start(subsystems.ServerIntent{Payload: subsystems.Payload{Code: intent}})
	builder.AddPut(subsystems.FlagKind, testFlag.Key, testFlag.Version, json.RawMessage(flagJSON(testFlag)))
	builder.AddDelete(subsystems.SegmentKind, "segment1", 6)
	changeSet, err := builder.Finish(selector)
	require.NoError(t, err)
	return changeSet
}

func TestUpdateFromChangeSetKeepsIntentSelectorAndOrder(t *testing.T) {
	selector := subsystems.NewSelector("state-2", 2)
	update, ok := UpdateFromChangeSet(*mustChangeSet(t, subsystems.IntentTransferChanges, selector))
	require.True(t, ok)
	assert.Equal(t, IntentChanges, update.Intent)
	assert.Equal(t, Selector{State: "state-2", Version: 2}, update.Selector)

	require.Len(t, update.Changes, 2)
	put, del := update.Changes[0], update.Changes[1]
	assert.Equal(t, KindFlag, put.Kind)
	assert.Equal(t, "flag1", put.Key)
	assert.Equal(t, 3, put.Version)
	assert.False(t, put.Deleted)
	assert.Equal(t, flagJSON(testFlag), put.Object.Bytes(), "the JSON is passed through unchanged")
	flag, err := put.Flag()
	require.NoError(t, err)
	assert.True(t, flag.On)

	assert.Equal(t, KindSegment, del.Kind)
	assert.Equal(t, "segment1", del.Key)
	assert.Equal(t, 6, del.Version)
	assert.True(t, del.Deleted)
	assert.Nil(t, del.Object)
}

func TestUpdateFromChangeSetDropsDeletesFromAFullTransfer(t *testing.T) {
	selector := subsystems.NewSelector("state-2", 2)
	update, ok := UpdateFromChangeSet(*mustChangeSet(t, subsystems.IntentTransferFull, selector))
	require.True(t, ok)
	assert.Equal(t, IntentFull, update.Intent)
	assert.Equal(t, Selector{State: "state-2", Version: 2}, update.Selector)

	// The change set also deletes segment1. A full update replaces all data, so only the put stays.
	require.Len(t, update.Changes, 1)
	assert.Equal(t, "flag1", update.Changes[0].Key)
	assert.False(t, update.Changes[0].Deleted)
}

func TestUpdateFromChangeSetIgnoresAChangeSetWithNoIntent(t *testing.T) {
	_, ok := UpdateFromChangeSet(subsystems.ChangeSet{})
	assert.False(t, ok)
}

func TestEvaluatorDataProviderReadsTheView(t *testing.T) {
	provider := NewEvaluatorDataProvider(viewOf(storeWith()), slog.Default())

	flag := provider.GetFeatureFlag("flag1")
	require.NotNil(t, flag)
	assert.Equal(t, 3, flag.Version)
	segment := provider.GetSegment("segment1")
	require.NotNil(t, segment)
	assert.Equal(t, 5, segment.Version)

	assert.Nil(t, provider.GetFeatureFlag("gone"), "a deleted flag reads as absent")
	assert.Nil(t, provider.GetFeatureFlag("never"))
	assert.Nil(t, provider.GetSegment("never"))
}

// staticView is a view over a fixed set of items, for the cases an SDK store cannot produce.
type staticView map[Kind]map[string]Item

func (v staticView) Initialized() bool           { return true }
func (v staticView) Snapshot() (Snapshot, error) { return Snapshot{}, nil }
func (v staticView) All(Kind) ([]Item, error)    { return nil, nil }
func (v staticView) Get(kind Kind, key string) (Item, bool, error) {
	item, ok := v[kind][key]
	return item, ok, nil
}

func TestEvaluatorDataProviderTreatsBadItemsAsAbsent(t *testing.T) {
	view := staticView{
		KindFlag:    {"bad": {Kind: KindFlag, Key: "bad", Object: NewJSONObject(KindFlag, []byte(`[`))}},
		KindSegment: {"bad": {Kind: KindSegment, Key: "bad", Object: NewJSONObject(KindSegment, []byte(`[`))}},
	}
	provider := NewEvaluatorDataProvider(view, slog.Default())
	assert.Nil(t, provider.GetFeatureFlag("bad"))
	assert.Nil(t, provider.GetSegment("bad"))

	assert.Nil(t, NewEvaluatorDataProvider(viewOf(failingStore{}), slog.Default()).GetFeatureFlag("flag1"),
		"a store error reads as absent")
}

func mustModelObject(t *testing.T, model any) Object {
	t.Helper()
	object, ok := newModelObject(model)
	require.True(t, ok)
	return object
}

func TestModelObjectAcceptsOnlyFlagsAndSegments(t *testing.T) {
	_, ok := newModelObject("not a model")
	assert.False(t, ok)
}
