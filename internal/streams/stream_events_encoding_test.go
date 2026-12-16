package streams

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest/testclient"

	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoreimpl"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"

	"github.com/stretchr/testify/assert"
)

// A full FDv1 payload holds every flag. The encoder must write each object from a store
// snapshot directly into the payload. A separate buffer for each object costs more time, and
// the objects keep those buffers for as long as the event exists.
func TestFDv1PutEventsFromAStoreSnapshotUseNoBufferPerObject(t *testing.T) {
	const flagCount = 2000
	view := manyFlagsView(flagCount)

	readOnly := testing.AllocsPerRun(5, func() {
		_, _ = view.Snapshot()
	})

	for _, tc := range []struct {
		name  string
		event func(snapshot dataview.Snapshot) string
	}{
		{"all stream", func(snapshot dataview.Snapshot) string {
			return MakeServerSidePutEvent(snapshot.Flags).Data()
		}},
		{"flags stream", func(snapshot dataview.Snapshot) string {
			return MakeServerSideFlagsOnlyPutEvent(snapshot.Flags).Data()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readAndEncode := testing.AllocsPerRun(5, func() {
				snapshot, _ := view.Snapshot()
				_ = tc.event(snapshot)
			})
			// The payload writer grows its buffer a small number of times. A buffer for each
			// object adds at least one allocation for each flag.
			assert.Less(t, readAndEncode-readOnly, float64(flagCount)/4,
				"encoding %d flags made %.0f allocations", flagCount, readAndEncode-readOnly)
		})
	}
}

// manyFlagsView returns a view of an SDK store that holds count flags. Each flag has a target,
// so its JSON is not trivially small.
func manyFlagsView(count int) dataview.View {
	flags := make([]ldstoretypes.KeyedItemDescriptor, 0, count)
	for i := 0; i < count; i++ {
		var users []string
		for u := 0; u < 20; u++ {
			users = append(users, fmt.Sprintf("user-%d-%d", i, u))
		}
		flag := ldbuilders.NewFlagBuilder(fmt.Sprintf("flag%d", i)).Version(1).On(true).
			AddTarget(0, users...).Build()
		flags = append(flags, ldstoretypes.KeyedItemDescriptor{
			Key:  flag.Key,
			Item: ldstoretypes.ItemDescriptor{Version: flag.Version, Item: &flag},
		})
	}
	store := testclient.NewFakeStore([]ldstoretypes.Collection{
		{Kind: ldstoreimpl.Features(), Items: flags},
		{Kind: ldstoreimpl.Segments(), Items: nil},
	})
	return dataview.FromSDKStore(func() subsystems.ReadOnlyDataStore { return store }, slog.Default())
}
