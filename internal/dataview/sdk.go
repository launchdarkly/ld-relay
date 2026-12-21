package dataview

import (
	"fmt"
	"log/slog"

	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoreimpl"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"
)

// FromSDKStore presents an SDK data store as a View. It exists only while an SDK client supplies
// relay's data, and goes away with the client.
//
// The function supplies the store on each read, because the store does not exist until the
// client starts. Until then the view is not initialized. The logger receives the store items
// that are not a flag or a segment. The SDK does not make such items, so a log entry shows a
// relay or SDK bug.
func FromSDKStore(store func() subsystems.ReadOnlyDataStore, logger *slog.Logger) View {
	return sdkView{store: store, logger: logger}
}

type sdkView struct {
	store  func() subsystems.ReadOnlyDataStore
	logger *slog.Logger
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
		Flags:    v.itemsFromSDK(KindFlag, data[ldstoreimpl.Features()]),
		Segments: v.itemsFromSDK(KindSegment, data[ldstoreimpl.Segments()]),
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
	// The SDK store keeps a deleted object as an entry with no item.
	if descriptor.Item == nil {
		return Item{}, false, nil
	}
	object, ok := v.modelObject(kind, key, descriptor.Item)
	if !ok {
		return Item{}, false, nil
	}
	return Item{Kind: kind, Key: key, Version: descriptor.Version, Object: object}, true, nil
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
	return v.itemsFromSDK(kind, descriptors), nil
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
			// Some SDK sources, such as the FDv1 poll fallback, send each deleted object in a full
			// transfer. A full update replaces all data, so it does not keep them.
			if intent == IntentFull {
				continue
			}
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

// itemsFromSDK converts the objects that exist. The SDK store also returns an entry for each
// deleted object, and a view does not contain those.
func (v sdkView) itemsFromSDK(kind Kind, descriptors []ldstoretypes.KeyedItemDescriptor) []Item {
	items := make([]Item, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.Item.Item == nil {
			continue
		}
		object, ok := v.modelObject(kind, descriptor.Key, descriptor.Item.Item)
		if !ok {
			continue
		}
		items = append(items, Item{
			Kind:    kind,
			Key:     descriptor.Key,
			Version: descriptor.Item.Version,
			Object:  object,
		})
	}
	return items
}

// modelObject wraps a store item. If the item is not a flag or a segment, modelObject logs it and
// returns false, and the view leaves the item out.
func (v sdkView) modelObject(kind Kind, key string, model any) (Object, bool) {
	object, ok := newModelObject(model)
	if !ok {
		v.logger.Error("SDK store holds an item that is not a flag or a segment; ignoring it",
			"kind", kind, "key", key, "type", fmt.Sprintf("%T", model))
	}
	return object, ok
}
