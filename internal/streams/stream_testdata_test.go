package streams

import (
	"encoding/json"
	"errors"
	"sync"

	"github.com/launchdarkly/ld-relay/v9/config"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/launchdarkly/eventsource"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
)

const (
	testSDKKey    = config.SDKKey("sdk-key")
	testMobileKey = config.MobileKey("mobile-key")
	testEnvID     = config.EnvironmentID("env-id")
)

var (
	fakeError           = errors.New("sorry")
	testFlag1           = ldbuilders.NewFlagBuilder("flag1").Version(1).On(true).Build()
	testFlag2           = ldbuilders.NewFlagBuilder("flag2").Version(1).On(false).Build()
	testSegment1        = ldbuilders.NewSegmentBuilder("segment1").Version(1).Build()
	testFlag1JSON, _    = ldmodel.NewJSONDataModelSerialization().MarshalFeatureFlag(testFlag1)
	testFlag2JSON, _    = ldmodel.NewJSONDataModelSerialization().MarshalFeatureFlag(testFlag2)
	testSegment1JSON, _ = ldmodel.NewJSONDataModelSerialization().MarshalSegment(testSegment1)
	fdv2ChangeSet, _    = subsystems.NewChangeSetBuilder().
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
	fdv2Update = toUpdate(fdv2ChangeSet)

	allData = []dataview.Item{flagItem(testFlag1), segmentItem(testSegment1)}
)

// toUpdate converts a change set the way the SDK boundary does. The tests build change sets with
// the SDK builder, because the SDK produces them in production.
func toUpdate(changeSet *subsystems.ChangeSet) dataview.Update {
	update, ok := dataview.UpdateFromChangeSet(*changeSet)
	if !ok {
		panic("change set has no intent")
	}
	return update
}

func flagItem(flag ldmodel.FeatureFlag) dataview.Item {
	raw, err := json.Marshal(flag)
	if err != nil {
		panic(err)
	}
	return dataview.Item{Kind: dataview.KindFlag, Key: flag.Key, Version: flag.Version,
		Object: dataview.NewJSONObject(dataview.KindFlag, raw)}
}

func segmentItem(segment ldmodel.Segment) dataview.Item {
	raw, err := json.Marshal(segment)
	if err != nil {
		panic(err)
	}
	return dataview.Item{Kind: dataview.KindSegment, Key: segment.Key, Version: segment.Version,
		Object: dataview.NewJSONObject(dataview.KindSegment, raw)}
}

// badObject is an object that cannot be encoded.
type badObject struct{}

func (badObject) Bytes() ([]byte, error) { return nil, fakeError }
func (badObject) Item() (any, error)     { return nil, fakeError }

type mockView struct {
	isInitializedFn func() bool
	snapshotFn      func() (dataview.Snapshot, error)
	omitted         []string

	lock sync.Mutex
}

// Omit records the key and the failure of each omitted item.
func (v *mockView) Omit(item dataview.Item, failure dataview.Failure, _ error) {
	v.lock.Lock()
	v.omitted = append(v.omitted, item.Key+":"+string(failure))
	v.lock.Unlock()
}

// Omitted returns the key and the failure of each omitted item, in order.
func (v *mockView) Omitted() []string {
	v.lock.Lock()
	defer v.lock.Unlock()
	return append([]string(nil), v.omitted...)
}

func newMockView() *mockView {
	v := &mockView{}
	v.setupIsInitialized(true)
	return v
}

func (v *mockView) setupIsInitialized(value bool) {
	v.setupIsInitializedFn(func() bool { return value })
}

func (v *mockView) setupIsInitializedFn(fn func() bool) {
	v.lock.Lock()
	v.isInitializedFn = fn
	v.lock.Unlock()
}

func (v *mockView) setupSnapshotFn(fn func() (dataview.Snapshot, error)) {
	v.lock.Lock()
	v.snapshotFn = fn
	v.lock.Unlock()
}

func (v *mockView) Initialized() bool {
	v.lock.Lock()
	fn := v.isInitializedFn
	v.lock.Unlock()
	if fn != nil {
		return fn()
	}
	return false
}

func (v *mockView) Snapshot() (dataview.Snapshot, error) {
	v.lock.Lock()
	fn := v.snapshotFn
	v.lock.Unlock()
	if fn != nil {
		return fn()
	}
	return dataview.Snapshot{}, nil
}

func (v *mockView) Get(kind dataview.Kind, key string) (dataview.Item, bool, error) {
	items, err := v.All(kind)
	if err != nil {
		return dataview.Item{}, false, err
	}
	for _, item := range items {
		if item.Key == key {
			return item, true, nil
		}
	}
	return dataview.Item{}, false, nil
}

func (v *mockView) All(kind dataview.Kind) ([]dataview.Item, error) {
	snapshot, err := v.Snapshot()
	if err != nil {
		return nil, err
	}
	switch kind {
	case dataview.KindFlag:
		return snapshot.Flags, nil
	case dataview.KindSegment:
		return snapshot.Segments, nil
	default:
		return nil, nil
	}
}

type simpleMockStore struct {
	initialized bool
	selector    dataview.Selector
	flags       []dataview.Item
	segments    []dataview.Item
}

// Omit does nothing. A test that checks omitted items uses mockView.
func (s simpleMockStore) Omit(dataview.Item, dataview.Failure, error) {}

func (s simpleMockStore) Initialized() bool {
	return s.initialized
}

func (s simpleMockStore) Snapshot() (dataview.Snapshot, error) {
	return dataview.Snapshot{Selector: s.selector, Flags: s.flags, Segments: s.segments}, nil
}

func (s simpleMockStore) Get(kind dataview.Kind, key string) (dataview.Item, bool, error) {
	items, _ := s.All(kind)
	for _, item := range items {
		if item.Key == key {
			return item, true, nil
		}
	}
	return dataview.Item{}, false, nil
}

func (s simpleMockStore) All(kind dataview.Kind) ([]dataview.Item, error) {
	switch kind {
	case dataview.KindFlag:
		return s.flags, nil
	case dataview.KindSegment:
		return s.segments, nil
	default:
		return nil, nil
	}
}

// makeMockStore returns a view of the models. A view holds only objects that exist, so it leaves
// out each deleted model.
func makeMockStore(
	flags []ldmodel.FeatureFlag,
	segments []ldmodel.Segment,
) simpleMockStore {
	ret := simpleMockStore{initialized: true}
	for _, f := range flags {
		if !f.Deleted {
			ret.flags = append(ret.flags, flagItem(f))
		}
	}
	for _, s := range segments {
		if !s.Deleted {
			ret.segments = append(ret.segments, segmentItem(s))
		}
	}
	return ret
}

// noOmit ignores omitted items, for tests that encode only good data.
func noOmit(dataview.Item, dataview.Failure, error) {}

// mustPatch returns the patch event, and panics if the item cannot be encoded. The tests encode
// only good data.
func mustPatch(event eventsource.Event, ok bool) eventsource.Event {
	if !ok {
		panic("item cannot be encoded")
	}
	return event
}
