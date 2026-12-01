package oldevents

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldtime"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	ldevents "github.com/launchdarkly/go-sdk-events/v3"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const userJSON = `{"key": "userkey", "privateAttrs": ["name"]}`

var expectedEventContext = ldevents.PreserializedContext(ldcontext.New("userkey"),
	[]byte(userJSON))

func requireParsedEvent(t *testing.T, data string, expectedType interface{}) OldEvent {
	e, err := UnmarshalEvent([]byte(data))
	require.NoError(t, err)
	require.IsType(t, expectedType, e)
	return e
}

func TestTranslateFeatureEvent(t *testing.T) {
	flagKey := "flagkey"
	expectedVersion := ldvalue.NewOptionalInt(11)
	expectedVariation := ldvalue.NewOptionalInt(1)
	expectedValue := ldvalue.String("b")
	expectedDefault := ldvalue.String("c")
	baseProps := ldevents.BaseEvent{CreationDate: ldtime.UnixMillisecondTime(1000), Context: expectedEventContext}
	baseJSON := `"kind": "feature", "creationDate": 1000, "key": "flagkey", "user": ` + userJSON +
		`, "value": "b", "default": "c"`
	flagVariations := []ldvalue.Value{ldvalue.String("a"), ldvalue.String("b")}
	debugTime := ldtime.UnixMillisecondTime(1000)

	basicFlag := ldbuilders.NewFlagBuilder(flagKey).Variations(flagVariations...).Build()
	flagWithTracking := ldbuilders.NewFlagBuilder(flagKey).Variations(flagVariations...).TrackEvents(true).Build()
	flagWithDebugging := ldbuilders.NewFlagBuilder(flagKey).Variations(flagVariations...).
		DebugEventsUntilDate(debugTime).Build()

	for _, p := range []struct {
		schemaVersion int
		input         string
		flag          ldmodel.FeatureFlag
		expected      ldevents.EvaluationData
	}{
		{
			schemaVersion: 1,
			input:         `{` + baseJSON + `, "version": 11}`,
			flag:          basicFlag,
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Version:       expectedVersion,
				Variation:     expectedVariation,
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 1,
			input:         `{` + baseJSON + `, "version": 11}`,
			flag:          flagWithTracking,
			expected: ldevents.EvaluationData{
				BaseEvent:        baseProps,
				Key:              "flagkey",
				Version:          expectedVersion,
				Variation:        expectedVariation,
				Value:            expectedValue,
				Default:          expectedDefault,
				RequireFullEvent: true,
				ForceSampling:    true,
			},
		},
		{
			schemaVersion: 1,
			input:         `{` + baseJSON + `, "version": 11}`,
			flag:          flagWithDebugging,
			expected: ldevents.EvaluationData{
				BaseEvent:            baseProps,
				Key:                  "flagkey",
				Version:              expectedVersion,
				Variation:            expectedVariation,
				Value:                expectedValue,
				Default:              expectedDefault,
				DebugEventsUntilDate: debugTime,
				ForceSampling:        true,
			},
		},
		{
			schemaVersion: 1,
			input:         `{` + baseJSON + `}`,
			// no flag data, because the lack of "version" means it's an unknown flag
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1}`,
			flag:          basicFlag,
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Version:       expectedVersion,
				Variation:     expectedVariation,
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1}`,
			flag:          basicFlag,
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Version:       expectedVersion,
				Variation:     expectedVariation,
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1, "trackEvents": false}`,
			// don't need flag data in this case because we see trackEvents
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Version:       expectedVersion,
				Variation:     expectedVariation,
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1, "trackEvents": true}`,
			// don't need flag data in this case because we see trackEvents
			expected: ldevents.EvaluationData{
				BaseEvent:        baseProps,
				Key:              "flagkey",
				Version:          expectedVersion,
				Variation:        expectedVariation,
				Value:            expectedValue,
				Default:          expectedDefault,
				RequireFullEvent: true,
				ForceSampling:    true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1, "debugEventsUntilDate": 1000}`,
			// don't need flag data in this case because we see debugEventsUntilDate
			expected: ldevents.EvaluationData{
				BaseEvent:            baseProps,
				Key:                  "flagkey",
				Version:              expectedVersion,
				Variation:            expectedVariation,
				Value:                expectedValue,
				Default:              expectedDefault,
				DebugEventsUntilDate: debugTime,
				ForceSampling:        true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `}`,
			// no flag data, because the lack of "version" means it's an unknown flag
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "excludeFromSummaries": true}`,
			// no flag data, because the lack of "version" means it's an unknown flag
			expected: ldevents.EvaluationData{
				BaseEvent:            baseProps,
				Key:                  "flagkey",
				Value:                expectedValue,
				Default:              expectedDefault,
				ForceSampling:        true,
				ExcludeFromSummaries: true,
			},
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "samplingRatio": 3}`,
			// no flag data, because the lack of "version" means it's an unknown flag
			expected: ldevents.EvaluationData{
				BaseEvent:     baseProps,
				Key:           "flagkey",
				Value:         expectedValue,
				Default:       expectedDefault,
				ForceSampling: true,
				SamplingRatio: ldvalue.NewOptionalInt(3),
			},
		},
	} {
		t.Run(p.input, func(t *testing.T) {
			fe := requireParsedEvent(t, p.input, FeatureEvent{}).(FeatureEvent)

			view := fakeView{initialized: true}
			if p.flag.Key != "" {
				view.flag = &p.flag
			}

			data, err := TranslateFeatureEvent(fe, p.schemaVersion, view)
			require.NoError(t, err)
			assert.Equal(t, p.expected, data)
		})
	}
}

func TestTranslateFeatureEventFailsFromDataStoreProblems(t *testing.T) {
	baseJSON := `"kind": "feature", "creationDate": 1000, "key": "flagkey", "user": ` + userJSON +
		`, "value": "b", "default": "c"`

	type params struct {
		schemaVersion int
		input         string
	}
	allParams := []params{
		{
			schemaVersion: 1,
			input:         `{` + baseJSON + `, "version": 11}`,
		},
		{
			schemaVersion: 2,
			input:         `{` + baseJSON + `, "version": 11, "variation": 1}`,
		},
	}

	t.Run("we need flag data but the view has no data yet", func(t *testing.T) {
		for _, p := range allParams {
			t.Run(p.input, func(t *testing.T) {
				fe := requireParsedEvent(t, p.input, FeatureEvent{}).(FeatureEvent)

				evalData, err := TranslateFeatureEvent(fe, p.schemaVersion, fakeView{})
				require.NoError(t, err, "the event is kept")
				assert.False(t, evalData.RequireFullEvent, "no flag properties are filled in")
				assert.Equal(t, fe.Key, evalData.Key)
			})
		}
	})

	t.Run("we need flag data but the store returns an error", func(t *testing.T) {
		for _, p := range allParams {
			t.Run(p.input, func(t *testing.T) {
				fe := requireParsedEvent(t, p.input, FeatureEvent{}).(FeatureEvent)

				fakeError := errors.New("sorry")
				view := fakeView{initialized: true, err: fakeError}

				_, err := TranslateFeatureEvent(fe, p.schemaVersion, view)
				assert.Equal(t, fakeError, err)
			})
		}
	})

	t.Run("we need flag data but the flag does not parse, so the event is kept", func(t *testing.T) {
		for _, p := range allParams {
			t.Run(p.input, func(t *testing.T) {
				fe := requireParsedEvent(t, p.input, FeatureEvent{}).(FeatureEvent)

				var omitted []string
				view := fakeView{initialized: true, raw: []byte(`{"key": 3}`), omitted: &omitted}

				evalData, err := TranslateFeatureEvent(fe, p.schemaVersion, view)
				require.NoError(t, err, "the event is kept")
				assert.False(t, evalData.RequireFullEvent, "no flag properties are filled in")
				assert.Equal(t, []string{"flagkey:parse"}, omitted)
			})
		}
	})
}

func TestTranslateIdentifyEvent(t *testing.T) {
	ie := requireParsedEvent(t,
		`{
			"kind": "identify",
			"creationDate": 1000,
			"key": "userkey",
			"user": `+userJSON+`
		}`, IdentifyEvent{}).(IdentifyEvent)
	data, err := TranslateIdentifyEvent(ie)
	require.NoError(t, err)
	assert.Equal(t, ldtime.UnixMillisecondTime(1000), data.CreationDate)
	assert.Equal(t, expectedEventContext, data.Context)
}

func TestTranslateCustomEvent(t *testing.T) {
	ce1 := requireParsedEvent(t,
		`{
			"kind": "custom",
			"creationDate": 1000,
			"key": "eventkey",
			"user": `+userJSON+`
		}`, CustomEvent{}).(CustomEvent)
	data1, err := TranslateCustomEvent(ce1)
	require.NoError(t, err)
	assert.Equal(t, ldtime.UnixMillisecondTime(1000), data1.CreationDate)
	assert.Equal(t, "eventkey", data1.Key)
	assert.Equal(t, expectedEventContext, data1.Context)
	assert.Equal(t, ldvalue.Null(), data1.Data)
	assert.False(t, data1.HasMetric)

	ce2 := requireParsedEvent(t,
		`{
			"kind": "custom",
			"creationDate": 1000,
			"key": "eventkey",
			"user": `+userJSON+`,
			"data": "hi"
		}`, CustomEvent{}).(CustomEvent)
	data2, err := TranslateCustomEvent(ce2)
	require.NoError(t, err)
	assert.Equal(t, ldtime.UnixMillisecondTime(1000), data2.CreationDate)
	assert.Equal(t, "eventkey", data2.Key)
	assert.Equal(t, expectedEventContext, data2.Context)
	assert.Equal(t, ldvalue.String("hi"), data2.Data)
	assert.False(t, data2.HasMetric)

	ce3 := requireParsedEvent(t,
		`{
			"kind": "custom",
			"creationDate": 1000,
			"key": "eventkey",
			"user": `+userJSON+`,
			"data": "hi",
			"metricValue": 1.5
		}`, CustomEvent{}).(CustomEvent)
	data3, err := TranslateCustomEvent(ce3)
	require.NoError(t, err)
	assert.Equal(t, ldtime.UnixMillisecondTime(1000), data3.CreationDate)
	assert.Equal(t, "eventkey", data3.Key)
	assert.Equal(t, expectedEventContext, data3.Context)
	assert.Equal(t, ldvalue.String("hi"), data3.Data)
	assert.True(t, data3.HasMetric)
	assert.Equal(t, float64(1.5), data3.MetricValue)
}

// fakeView holds at most one flag. It returns that flag for every key.
type fakeView struct {
	initialized bool
	flag        *ldmodel.FeatureFlag
	raw         []byte
	err         error
	omitted     *[]string
}

// Omit records the key and the failure of the item, if the test asks for that.
func (v fakeView) Omit(item dataview.Item, failure dataview.Failure, _ error) {
	if v.omitted != nil {
		*v.omitted = append(*v.omitted, item.Key+":"+string(failure))
	}
}

func (v fakeView) Initialized() bool { return v.initialized }

func (v fakeView) Snapshot() (dataview.Snapshot, error) {
	panic("should not be called in tests")
}

func (v fakeView) Get(kind dataview.Kind, key string) (dataview.Item, bool, error) {
	if v.err != nil {
		return dataview.Item{}, false, v.err
	}
	raw := v.raw
	if v.flag != nil {
		raw, _ = json.Marshal(v.flag)
	}
	if raw == nil {
		return dataview.Item{}, false, nil
	}
	return dataview.Item{Kind: kind, Key: key, Object: dataview.NewJSONObject(kind, raw)}, true, nil
}

func (v fakeView) All(dataview.Kind) ([]dataview.Item, error) {
	panic("should not be called in tests")
}
