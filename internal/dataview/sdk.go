package dataview

import (
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoreimpl"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"
)

// FromSDKStore presents an SDK data store as a View.
//
// The function supplies the store on each read, because an environment gets its store only when
// its SDK client starts. Until then the function returns nil, and the view is not initialized.
//
// This adapter exists only while an SDK client supplies relay's data.
func FromSDKStore(store func() subsystems.ReadOnlyDataStore) View {
	return sdkView{store: store}
}

type sdkView struct {
	store func() subsystems.ReadOnlyDataStore
}

func (v sdkView) Initialized() bool {
	store := v.store()
	return store != nil && store.IsInitialized()
}

func (v sdkView) Snapshot() (Snapshot, error) {
	store := v.store()
	if store == nil {
		return Snapshot{}, nil
	}
	data, selector, err := store.Snapshot()
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		Selector: selectorFromSDK(selector),
		Flags:    itemsFromSDK(KindFlag, data[ldstoreimpl.Features()]),
		Segments: itemsFromSDK(KindSegment, data[ldstoreimpl.Segments()]),
	}, nil
}

func (v sdkView) Get(kind Kind, key string) (Item, bool, error) {
	store := v.store()
	dataKind, known := sdkKind(kind)
	if store == nil || !known {
		return Item{}, false, nil
	}
	descriptor, err := store.Get(dataKind, key)
	if err != nil {
		return Item{}, false, err
	}
	// The SDK store reports a missing item with version -1 and no item.
	if descriptor.Item == nil && descriptor.Version < 0 {
		return Item{}, false, nil
	}
	return itemFromSDK(kind, key, descriptor), true, nil
}

func (v sdkView) All(kind Kind) ([]Item, error) {
	store := v.store()
	dataKind, known := sdkKind(kind)
	if store == nil || !known {
		return nil, nil
	}
	descriptors, err := store.GetAll(dataKind)
	if err != nil {
		return nil, err
	}
	return itemsFromSDK(kind, descriptors), nil
}

// UpdateFromChangeSet converts an SDK change set into an Update. The boolean is false for a change
// set that has no intent, which tells a consumer to do nothing.
func UpdateFromChangeSet(changeSet subsystems.ChangeSet) (Update, bool) {
	var intent Intent
	switch changeSet.IntentCode() {
	case subsystems.IntentTransferFull:
		intent = IntentFull
	case subsystems.IntentTransferChanges:
		intent = IntentChanges
	default:
		return Update{}, false
	}
	changes := make([]Item, 0, len(changeSet.Changes()))
	for _, change := range changeSet.Changes() {
		item := Item{Kind: Kind(change.Kind), Key: change.Key, Version: change.Version}
		if change.Action == subsystems.ChangeTypeDelete {
			item.Deleted = true
		} else {
			item.Object = NewJSONObject(item.Kind, change.Object)
		}
		changes = append(changes, item)
	}
	return Update{Intent: intent, Selector: selectorFromSDK(changeSet.Selector()), Changes: changes}, true
}

func selectorFromSDK(selector subsystems.Selector) Selector {
	if !selector.IsDefined() {
		return Selector{}
	}
	return Selector{State: selector.State(), Version: selector.Version()}
}

func sdkKind(kind Kind) (ldstoretypes.DataKind, bool) {
	switch kind {
	case KindFlag:
		return ldstoreimpl.Features(), true
	case KindSegment:
		return ldstoreimpl.Segments(), true
	default:
		return nil, false
	}
}

func itemsFromSDK(kind Kind, descriptors []ldstoretypes.KeyedItemDescriptor) []Item {
	items := make([]Item, 0, len(descriptors))
	for _, descriptor := range descriptors {
		items = append(items, itemFromSDK(kind, descriptor.Key, descriptor.Item))
	}
	return items
}

func itemFromSDK(kind Kind, key string, descriptor ldstoretypes.ItemDescriptor) Item {
	item := Item{Kind: kind, Key: key, Version: descriptor.Version}
	if descriptor.Item == nil {
		item.Deleted = true
	} else {
		item.Object = newModelObject(descriptor.Item)
	}
	return item
}
