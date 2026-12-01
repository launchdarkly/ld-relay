package dataview

import (
	"sync"

	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
)

// NewJSONObject returns an Object for JSON as it arrived. It parses the JSON when a caller first
// asks for the model, and keeps the result.
func NewJSONObject(kind Kind, raw []byte) Object {
	return &jsonObject{kind: kind, raw: raw}
}

type jsonObject struct {
	kind Kind
	raw  []byte

	once   sync.Once
	parsed any
	err    error
}

func (o *jsonObject) Bytes() []byte {
	return o.raw
}

func (o *jsonObject) Item() (any, error) {
	o.once.Do(func() {
		switch o.kind {
		case KindFlag:
			var flag ldmodel.FeatureFlag
			if o.err = flag.UnmarshalJSON(o.raw); o.err == nil {
				o.parsed = &flag
			}
		case KindSegment:
			var segment ldmodel.Segment
			if o.err = segment.UnmarshalJSON(o.raw); o.err == nil {
				o.parsed = &segment
			}
		}
	})
	return o.parsed, o.err
}

// newModelObject returns an Object for a model that is already parsed. It serializes the model
// when a caller first asks for the JSON, and keeps the result.
func newModelObject(model any) Object {
	return &modelObject{model: model}
}

type modelObject struct {
	model any

	once sync.Once
	raw  []byte
}

func (o *modelObject) Bytes() []byte {
	o.once.Do(func() {
		w := jwriter.NewWriter()
		switch typed := o.model.(type) {
		case *ldmodel.FeatureFlag:
			ldmodel.MarshalFeatureFlagToJSONWriter(*typed, &w)
		case *ldmodel.Segment:
			ldmodel.MarshalSegmentToJSONWriter(*typed, &w)
		default:
			w.Null()
		}
		o.raw = w.Bytes()
	})
	return o.raw
}

func (o *modelObject) Item() (any, error) {
	return o.model, nil
}
