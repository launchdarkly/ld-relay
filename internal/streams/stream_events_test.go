package streams

import (
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMakeServerSidePutEvents(t *testing.T) {
	allData := []dataview.Item{flagItem(testFlag1), flagItem(testFlag2), segmentItem(testSegment1)}

	t.Run("all stream", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/",
	"data": {
		"flags": {
			"flag1": ` + string(testFlag1JSON) + `,
			"flag2": ` + string(testFlag2JSON) + `
		},
		"segments": {
			"segment1": ` + string(testSegment1JSON) + `
		}
	}
}`

		event := MakeServerSidePutEvent(allData, noOmit)

		assert.Equal(t, "put", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})

	t.Run("flags stream", func(t *testing.T) {
		expectedJSON := `
{
	"flag1": ` + string(testFlag1JSON) + `,
	"flag2": ` + string(testFlag2JSON) + `
}`

		event := MakeServerSideFlagsOnlyPutEvent(allData, noOmit)

		assert.Equal(t, "put", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})
}

func TestServerSidePatchEvents(t *testing.T) {
	t.Run("all stream - flag", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/flags/flag1",
	"data": ` + string(testFlag1JSON) + `
}`
		event, ok := MakeServerSidePatchEvent(flagItem(testFlag1), noOmit)
		require.True(t, ok)
		assert.Equal(t, "patch", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})

	t.Run("all stream - segment", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/segments/segment1",
	"data": ` + string(testSegment1JSON) + `
}`
		event, ok := MakeServerSidePatchEvent(segmentItem(testSegment1), noOmit)
		require.True(t, ok)
		assert.Equal(t, "patch", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})

	t.Run("flags stream", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/flag1",
	"data": ` + string(testFlag1JSON) + `
}`
		event, ok := MakeServerSideFlagsOnlyPatchEvent(flagItem(testFlag1), noOmit)
		require.True(t, ok)
		assert.Equal(t, "patch", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})
}

func TestServerSideDeleteEvents(t *testing.T) {
	t.Run("all stream - flag", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/flags/flag1",
	"version": 1
}`
		event := MakeServerSideDeleteEvent(dataview.KindFlag, "flag1", 1)
		assert.Equal(t, "delete", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})

	t.Run("all stream - segment", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/segments/segment1",
	"version": 1
}`
		event := MakeServerSideDeleteEvent(dataview.KindSegment, "segment1", 1)
		assert.Equal(t, "delete", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})

	t.Run("flags stream", func(t *testing.T) {
		expectedJSON := `
{
	"path": "/flag1",
	"version": 1
}`
		event := MakeServerSideFlagsOnlyDeleteEvent("flag1", 1)
		assert.Equal(t, "delete", event.Event())
		assert.JSONEq(t, expectedJSON, event.Data())
		assert.Equal(t, "", event.Id())
	})
}

func TestMakePingEvent(t *testing.T) {
	event := MakePingEvent()
	assert.Equal(t, "ping", event.Event())
	assert.Equal(t, " ", event.Data())
	assert.Equal(t, "", event.Id())
}

func TestServerSideEventsSendStoredJSON(t *testing.T) {
	// The spacing and the unknown property show that the event holds the stored bytes, not a new
	// encoding of a parsed model.
	stored := `{ "key": "flag1", "version": 3, "on": true, "futureProperty": [1, 2] }`
	item := dataview.Item{Kind: dataview.KindFlag, Key: "flag1", Version: 3,
		Object: dataview.NewJSONObject(dataview.KindFlag, []byte(stored))}

	t.Run("put", func(t *testing.T) {
		event := MakeServerSidePutEvent([]dataview.Item{item}, noOmit)
		assert.Equal(t, `{"path":"/","data":{"flags":{"flag1":`+stored+`},"segments":{}}}`, event.Data())
	})

	t.Run("flags-only put", func(t *testing.T) {
		event := MakeServerSideFlagsOnlyPutEvent([]dataview.Item{item}, noOmit)
		assert.Equal(t, `{"flag1":`+stored+`}`, event.Data())
	})

	t.Run("patch", func(t *testing.T) {
		event, ok := MakeServerSidePatchEvent(item, noOmit)
		require.True(t, ok)
		assert.Equal(t, `{"path":"/flags/flag1","data":`+stored+`}`, event.Data())
	})

	t.Run("FDv2 put-object", func(t *testing.T) {
		events := MakeEventsForApplyDelta([]dataview.Item{item}, dataview.Selector{State: "s", Version: 1}, noOmit)
		require.Len(t, events, 2)
		assert.Equal(t, `{"version":3,"kind":"flag","key":"flag1","object":`+stored+`}`, events[0].Data())
	})
}

func TestServerSideEventsOmitItemsThatCannotBeEncoded(t *testing.T) {
	bad := dataview.Item{Kind: dataview.KindFlag, Key: "bad", Version: 1, Object: badObject{}}
	good := flagItem(testFlag1)
	selector := dataview.Selector{State: "s", Version: 1}
	view := newMockView()

	put := MakeServerSidePutEvent([]dataview.Item{bad, good}, view.Omit)
	assert.JSONEq(t, `{"path":"/","data":{"flags":{"flag1":`+string(testFlag1JSON)+`},"segments":{}}}`, put.Data())

	flagsPut := MakeServerSideFlagsOnlyPutEvent([]dataview.Item{bad, good}, view.Omit)
	assert.JSONEq(t, `{"flag1":`+string(testFlag1JSON)+`}`, flagsPut.Data())

	_, ok := MakeServerSidePatchEvent(bad, view.Omit)
	assert.False(t, ok)

	_, ok = MakeServerSideFlagsOnlyPatchEvent(bad, view.Omit)
	assert.False(t, ok)

	basis := MakeEventsForSetBasis([]dataview.Item{bad, good}, selector, view.Omit)
	require.Len(t, basis, 3)
	assert.Equal(t, "server-intent", basis[0].Event())
	assert.Contains(t, basis[1].Data(), `"key":"flag1"`)
	assert.Equal(t, "payload-transferred", basis[2].Event())

	delta := MakeEventsForApplyDelta([]dataview.Item{bad, good}, selector, view.Omit)
	require.Len(t, delta, 2)
	assert.Contains(t, delta[0].Data(), `"key":"flag1"`)
	assert.Equal(t, "payload-transferred", delta[1].Event())

	assert.Equal(t, []string{"bad:encode", "bad:encode", "bad:encode", "bad:encode", "bad:encode", "bad:encode"},
		view.Omitted(), "each event reports the item it leaves out")
}

func TestFDv2EventsForDeletedChanges(t *testing.T) {
	deleted := dataview.Item{Kind: dataview.KindSegment, Key: "segment1", Version: 4, Deleted: true}
	selector := dataview.Selector{State: "s", Version: 2}

	events := MakeEventsForApplyDelta([]dataview.Item{deleted}, selector, noOmit)
	require.Len(t, events, 2)
	assert.Equal(t, "delete-object", events[0].Event())
	assert.JSONEq(t, `{"version":4,"kind":"segment","key":"segment1"}`, events[0].Data())
	assert.Equal(t, "payload-transferred", events[1].Event())
	assert.JSONEq(t, `{"state":"s","version":2}`, events[1].Data())
}
