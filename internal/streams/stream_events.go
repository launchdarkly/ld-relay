package streams

import (
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/util"

	"github.com/launchdarkly/eventsource"
	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
)

// This file defines the format for all SSE events published by Relay. Its functions are normally only
// used by the streams package, but they are exported for testing.

// fdv1PathName is the name of each kind in an FDv1 event path.
var fdv1PathName = map[dataview.Kind]string{ //nolint:gochecknoglobals
	dataview.KindFlag:    "flags",
	dataview.KindSegment: "segments",
}

// We use StringMemoizer for these events because the same event may get broadcast to many connected
// clients, and the SSE server code will call the event's Data() method again for each client-- but
// sometimes there aren't any connected clients at all, in which case we don't want to bother with
// computing a bunch of JSON output.

type deferredEvent struct {
	name   string
	result *util.StringMemoizer
}

func (e deferredEvent) Event() string { return e.name }
func (e deferredEvent) Id() string    { return "" } //nolint:revive
func (e deferredEvent) Data() string  { return e.result.Get() }

// fdv2Event is a pre-rendered SSE event for the FDv2 protocol. The data string is
// encoded exactly once, when the event is constructed.
type fdv2Event struct {
	name subsystems.EventName
	data string
}

func (e fdv2Event) Event() string { return string(e.name) }
func (e fdv2Event) Id() string    { return "" } //nolint:revive
func (e fdv2Event) Data() string  { return e.data }

// The encoders below produce the same JSON as marshaling the corresponding
// subsystems event types (ServerIntent, PutObject, DeleteObject, Selector), but in a
// single jwriter pass. In particular, a change's pre-serialized object is embedded
// verbatim instead of being re-parsed and compacted by encoding/json.

func makeServerIntentEvent(payload subsystems.Payload) eventsource.Event {
	w := jwriter.NewWriter()
	obj := w.Object()
	payloads := obj.Name("payloads").Array()
	payloadObj := payloads.Object()
	payloadObj.Name("id").String(payload.ID)
	payloadObj.Name("target").Int(payload.Target)
	payloadObj.Name("intentCode").String(string(payload.Code))
	payloadObj.Name("reason").String(payload.Reason)
	payloadObj.End()
	payloads.End()
	obj.End()
	return fdv2Event{name: subsystems.EventServerIntent, data: string(w.Bytes())}
}

// usableBytes returns the JSON of the item. If the item has no usable JSON, usableBytes gives the
// item to omit and returns false. The caller then leaves the item out and sends the other items.
func usableBytes(item dataview.Item, omit dataview.OmitFunc) ([]byte, bool) {
	raw, err := item.Object.Bytes()
	if err != nil {
		omit(item, dataview.FailureEncode, err)
		return nil, false
	}
	return raw, true
}

func makePutObjectEvent(item dataview.Item, raw []byte) eventsource.Event {
	w := jwriter.NewWriter()
	obj := w.Object()
	obj.Name("version").Int(item.Version)
	obj.Name("kind").String(string(item.Kind))
	obj.Name("key").String(item.Key)
	obj.Name("object").Raw(raw)
	obj.End()
	return fdv2Event{name: subsystems.EventPutObject, data: string(w.Bytes())}
}

func makeDeleteObjectEvent(item dataview.Item) eventsource.Event {
	w := jwriter.NewWriter()
	obj := w.Object()
	obj.Name("version").Int(item.Version)
	obj.Name("kind").String(string(item.Kind))
	obj.Name("key").String(item.Key)
	obj.End()
	return fdv2Event{name: subsystems.EventDeleteObject, data: string(w.Bytes())}
}

func makePayloadTransferredEvent(selector dataview.Selector) eventsource.Event {
	w := jwriter.NewWriter()
	obj := w.Object()
	obj.Name("state").String(selector.State)
	obj.Name("version").Int(selector.Version)
	obj.End()
	return fdv2Event{name: subsystems.EventPayloadTransferred, data: string(w.Bytes())}
}

// MakeEventsForUpToDate creates the FDv2 events that tell a client its basis is current.
func MakeEventsForUpToDate(selector dataview.Selector) []eventsource.Event {
	return []eventsource.Event{makeServerIntentEvent(subsystems.Payload{
		ID:     selector.State,
		Target: selector.Version,
		Code:   subsystems.IntentNone,
		Reason: "up-to-date",
	})}
}

// MakeEventsForSetBasis creates the FDv2 events that replace all of a client's data with the
// items. An item that has no usable JSON goes to omit, and the events leave it out.
func MakeEventsForSetBasis(items []dataview.Item, selector dataview.Selector, omit dataview.OmitFunc) []eventsource.Event {
	events := make([]eventsource.Event, 0, len(items)+2)
	events = append(events, makeServerIntentEvent(subsystems.Payload{
		ID:     selector.State,
		Target: selector.Version,
		Code:   subsystems.IntentTransferFull,
		Reason: "cant-catchup",
	}))
	for _, item := range items {
		if raw, ok := usableBytes(item, omit); ok {
			events = append(events, makePutObjectEvent(item, raw))
		}
	}
	return append(events, makePayloadTransferredEvent(selector))
}

// MakeEventsForApplyDelta creates the FDv2 events that apply the changes to a client's data. A
// change that has no usable JSON goes to omit, and the events leave it out.
func MakeEventsForApplyDelta(changes []dataview.Item, selector dataview.Selector, omit dataview.OmitFunc) []eventsource.Event {
	events := make([]eventsource.Event, 0, len(changes)+1)
	for _, change := range changes {
		if change.Deleted {
			events = append(events, makeDeleteObjectEvent(change))
			continue
		}
		if raw, ok := usableBytes(change, omit); ok {
			events = append(events, makePutObjectEvent(change, raw))
		}
	}
	return append(events, makePayloadTransferredEvent(selector))
}

// MakeServerSidePutEvent creates a "put" event for server-side SDKs. The event contains the flags
// and the segments in items. FDv1 has no other kinds, so the event omits them. An item that has
// no usable JSON goes to omit, and the event leaves it out.
func MakeServerSidePutEvent(items []dataview.Item, omit dataview.OmitFunc) eventsource.Event {
	flags := encodeItems(items, dataview.KindFlag, omit)
	segments := encodeItems(items, dataview.KindSegment, omit)
	return deferredEvent{
		name: "put",
		result: util.NewStringMemoizer(func() string {
			w := jwriter.NewWriter()
			obj := w.Object()
			obj.Name("path").String("/")
			dataObj := obj.Name("data").Object()
			writeEncodedItems(dataObj.Name("flags"), flags)
			writeEncodedItems(dataObj.Name("segments"), segments)
			dataObj.End()
			obj.End()
			return string(w.Bytes())
		}),
	}
}

// MakeServerSideFlagsOnlyPutEvent creates a "put" event for old server-side SDKs that use the
// flags-only stream. The event contains only the flags in items. A flag that has no usable JSON
// goes to omit, and the event leaves it out.
func MakeServerSideFlagsOnlyPutEvent(items []dataview.Item, omit dataview.OmitFunc) eventsource.Event {
	flags := encodeItems(items, dataview.KindFlag, omit)
	return deferredEvent{
		name: "put",
		result: util.NewStringMemoizer(func() string {
			w := jwriter.NewWriter()
			writeEncodedItems(&w, flags)
			return string(w.Bytes())
		}),
	}
}

// MakeServerSidePatchEvent creates a "patch" event for server-side SDKs. If the item has no
// usable JSON, the item goes to omit, and the boolean is false.
func MakeServerSidePatchEvent(item dataview.Item, omit dataview.OmitFunc) (eventsource.Event, bool) {
	return makePatchEvent(item, false, omit)
}

// MakeServerSideFlagsOnlyPatchEvent creates a "patch" event for old server-side SDKs that use
// the flags-only stream. If the item has no usable JSON, the item goes to omit, and the boolean
// is false.
func MakeServerSideFlagsOnlyPatchEvent(item dataview.Item, omit dataview.OmitFunc) (eventsource.Event, bool) {
	return makePatchEvent(item, true, omit)
}

// MakeServerSideDeleteEvent creates a "delete" event for server-side SDKs.
func MakeServerSideDeleteEvent(kind dataview.Kind, key string, version int) eventsource.Event {
	return makeDeleteEvent(kind, key, version, false)
}

// MakeServerSideFlagsOnlyDeleteEvent creates a "delete" event for old server-side SDKs that use the
// flags-only stream.
func MakeServerSideFlagsOnlyDeleteEvent(key string, version int) eventsource.Event {
	return makeDeleteEvent(dataview.KindFlag, key, version, true)
}

// MakePingEvent creates a "ping" event for client-side SDKs.
func MakePingEvent() eventsource.Event {
	return deferredEvent{
		name:   "ping",
		result: util.NewStringMemoizer(func() string { return " " }),
	}
	// We need to send a space for the event data, instead of an empty string; otherwise the data field
	// is not published by eventsource, causing the event to be ignored.
}

// encodedItem is an FDv1 item with its JSON.
type encodedItem struct {
	key string
	raw []byte
}

// encodeItems gets the JSON of each item of one kind. It gets the JSON before the event exists,
// so that each omitted item is reported one time, when the event is made.
func encodeItems(items []dataview.Item, kind dataview.Kind, omit dataview.OmitFunc) []encodedItem {
	var ret []encodedItem
	for _, item := range items {
		if item.Kind != kind {
			continue
		}
		if raw, ok := usableBytes(item, omit); ok {
			ret = append(ret, encodedItem{key: item.Key, raw: raw})
		}
	}
	return ret
}

func writeEncodedItems(w *jwriter.Writer, items []encodedItem) {
	obj := w.Object()
	for _, item := range items {
		obj.Name(item.key).Raw(item.raw)
	}
	obj.End()
}

func makePatchEvent(item dataview.Item, oldStylePath bool, omit dataview.OmitFunc) (eventsource.Event, bool) {
	raw, ok := usableBytes(item, omit)
	if !ok {
		return nil, false
	}
	path := makePath(item.Kind, item.Key, oldStylePath)
	return deferredEvent{
		name: "patch",
		result: util.NewStringMemoizer(func() string {
			w := jwriter.NewWriter()
			obj := w.Object()
			obj.Name("path").String(path)
			obj.Name("data").Raw(raw)
			obj.End()
			return string(w.Bytes())
		}),
	}, true
}

func makeDeleteEvent(kind dataview.Kind, key string, version int, oldStylePath bool) eventsource.Event {
	path := makePath(kind, key, oldStylePath)
	return deferredEvent{
		name: "delete",
		result: util.NewStringMemoizer(func() string {
			w := jwriter.NewWriter()
			obj := w.Object()
			obj.Name("path").String(path)
			obj.Name("version").Int(version)
			obj.End()
			return string(w.Bytes())
		}),
	}
}

func makePath(kind dataview.Kind, key string, oldStylePath bool) string {
	if oldStylePath {
		return "/" + key
	}
	return "/" + fdv1PathName[kind] + "/" + key
}

// isFDv1Kind reports whether FDv1 can carry objects of the kind. FDv1 has no path for other
// kinds, so the FDv1 streams do not send them.
func isFDv1Kind(kind dataview.Kind) bool {
	_, ok := fdv1PathName[kind]
	return ok
}
