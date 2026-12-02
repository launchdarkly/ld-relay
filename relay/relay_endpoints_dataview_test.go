package relay

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/basictypes"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest/testclient"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	ldeval "github.com/launchdarkly/go-server-sdk-evaluation/v3"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoreimpl"
	"github.com/launchdarkly/go-server-sdk/v7/subsystems/ldstoretypes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPHPAllFlagsEtagIgnoresDeletedFlags checks that the /sdk/flags Etag depends only on the flags
// that exist. The view holds no deleted flags, so a deletion that the store keeps as a placeholder
// does not change the Etag.
func TestPHPAllFlagsEtagIgnoresDeletedFlags(t *testing.T) {
	etagOf := func(items ...ldstoretypes.KeyedItemDescriptor) string {
		store := testclient.NewFakeStore([]ldstoretypes.Collection{
			{Kind: ldstoreimpl.Features(), Items: items},
			{Kind: ldstoreimpl.Segments(), Items: []ldstoretypes.KeyedItemDescriptor{}},
		})
		req := buildPreRoutedRequest("GET", nil, make(http.Header), nil, envWithStore(store))
		w := httptest.NewRecorder()
		pollAllFlagsHandler(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Header().Get("Etag")
	}

	live := etagOf(liveFlag("live-flag"))
	assert.NotEmpty(t, live)
	assert.Equal(t, live, etagOf(liveFlag("live-flag"), tombstone("deleted-flag", 7)))
	assert.NotEqual(t, live, etagOf(liveFlag("live-flag"), liveFlag("other-flag")))
}

// TestEvaluateFlagsLeavesOutAFlagThatDoesNotParse checks that a flag that does not parse is left out
// of the results, and that the other flags are still evaluated.
func TestEvaluateFlagsLeavesOutAFlagThatDoesNotParse(t *testing.T) {
	flag := ldbuilders.NewFlagBuilder("good").Version(1).SingleVariation(ldvalue.String("v")).Build()
	flag.ClientSideAvailability.UsingEnvironmentID = true
	good := dataview.Item{Kind: dataview.KindFlag, Key: flag.Key, Version: flag.Version,
		Object: dataview.NewJSONObject(dataview.KindFlag, mustMarshalJSON(flag))}
	bad := dataview.Item{Kind: dataview.KindFlag, Key: "bad", Version: 1,
		Object: dataview.NewJSONObject(dataview.KindFlag, []byte(`{"key": 3}`))}

	evaluator := ldeval.NewEvaluator(dataview.NewEvaluatorDataProvider(emptyView{}, slog.Default()))

	results := evaluateFlags(evaluator, []dataview.Item{bad, good}, basictypes.JSClientSDK, ldcontext.New("user"),
		slog.Default())

	require.Len(t, results, 1)
	assert.Equal(t, "good", results[0].Flag.Key)
	assert.Equal(t, ldvalue.String("v"), results[0].Detail.Value)
}

// emptyView holds no data. The test flag has no prerequisites or segments, so the evaluator does
// not read from it.
type emptyView struct{}

func (emptyView) Initialized() bool                    { return true }
func (emptyView) Snapshot() (dataview.Snapshot, error) { return dataview.Snapshot{}, nil }
func (emptyView) All(dataview.Kind) ([]dataview.Item, error) {
	return nil, nil
}
func (emptyView) Get(dataview.Kind, string) (dataview.Item, bool, error) {
	return dataview.Item{}, false, nil
}
