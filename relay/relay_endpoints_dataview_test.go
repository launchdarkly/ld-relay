package relay

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/basictypes"
	"github.com/launchdarkly/ld-relay/v9/internal/dataview"
	"github.com/launchdarkly/ld-relay/v9/internal/sharedtest/testclient"

	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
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

// TestEvaluateFlagsOmitsAFlagThatDoesNotParse checks that a flag that does not parse is left out of
// the results and reported, and that the other flags are still evaluated.
func TestEvaluateFlagsOmitsAFlagThatDoesNotParse(t *testing.T) {
	flag := ldbuilders.NewFlagBuilder("good").Version(1).SingleVariation(ldvalue.String("v")).Build()
	flag.ClientSideAvailability.UsingEnvironmentID = true
	good := dataview.Item{Kind: dataview.KindFlag, Key: flag.Key, Version: flag.Version,
		Object: dataview.NewJSONObject(dataview.KindFlag, mustMarshalJSON(flag))}
	bad := dataview.Item{Kind: dataview.KindFlag, Key: "bad", Version: 1,
		Object: dataview.NewJSONObject(dataview.KindFlag, []byte(`{"key": 3}`))}

	evaluator := ldeval.NewEvaluator(dataview.NewEvaluatorDataProvider(emptyView{}, slog.Default()))

	var omitted []string
	omit := func(item dataview.Item, failure dataview.Failure, _ error) {
		omitted = append(omitted, item.Key+":"+string(failure))
	}
	results := evaluateFlags(evaluator, []dataview.Item{bad, good}, basictypes.JSClientSDK, ldcontext.New("user"), omit)

	require.Len(t, results, 1)
	assert.Equal(t, "good", results[0].Flag.Key)
	assert.Equal(t, ldvalue.String("v"), results[0].Detail.Value)
	assert.Equal(t, []string{"bad:parse"}, omitted)
}

// noOmit ignores omitted items, for tests that use only good data.
func noOmit(dataview.Item, dataview.Failure, error) {}

// emptyView holds no data. The test flag has no prerequisites or segments, so the evaluator does
// not read from it.
type emptyView struct{}

func (emptyView) Omit(dataview.Item, dataview.Failure, error) {}
func (emptyView) Initialized() bool                           { return true }
func (emptyView) Snapshot() (dataview.Snapshot, error)        { return dataview.Snapshot{}, nil }
func (emptyView) All(dataview.Kind) ([]dataview.Item, error) {
	return nil, nil
}
func (emptyView) Get(dataview.Kind, string) (dataview.Item, bool, error) {
	return dataview.Item{}, false, nil
}

// unencodableObject is an object whose JSON cannot be produced.
type unencodableObject struct{}

func (unencodableObject) Bytes() ([]byte, error) { return nil, errors.New("cannot encode") }
func (unencodableObject) Item() (any, error)     { return nil, errors.New("cannot parse") }

// TestWriteItemsAsMapOmitsAnItemThatCannotBeEncoded checks that the polling payload leaves out an
// item without JSON, reports it, and keeps the other items.
func TestWriteItemsAsMapOmitsAnItemThatCannotBeEncoded(t *testing.T) {
	good := dataview.Item{Kind: dataview.KindFlag, Key: "good", Version: 1,
		Object: dataview.NewJSONObject(dataview.KindFlag, []byte(`{"key":"good"}`))}
	bad := dataview.Item{Kind: dataview.KindFlag, Key: "bad", Version: 1, Object: unencodableObject{}}

	var omitted []string
	omit := func(item dataview.Item, failure dataview.Failure, _ error) {
		omitted = append(omitted, item.Key+":"+string(failure))
	}
	w := jwriter.NewWriter()
	writeItemsAsMap(&w, []dataview.Item{bad, good}, omit)

	require.NoError(t, w.Error())
	assert.JSONEq(t, `{"good":{"key":"good"}}`, string(w.Bytes()))
	assert.Equal(t, []string{"bad:encode"}, omitted)
}
