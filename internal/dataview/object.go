package dataview

import (
	"fmt"
	"sync"

	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
)

// NewJSONObject returns an Object for JSON that a source supplied. Bytes returns that JSON with
// no change. Item parses the JSON when a caller first asks for the model, and keeps the result.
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

func (o *jsonObject) Bytes() ([]byte, error) {
	return o.raw, nil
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
	err  error
}

func (o *modelObject) Bytes() ([]byte, error) {
	o.once.Do(func() {
		w := jwriter.NewWriter()
		switch typed := o.model.(type) {
		case *ldmodel.FeatureFlag:
			ldmodel.MarshalFeatureFlagToJSONWriter(*typed, &w)
		case *ldmodel.Segment:
			ldmodel.MarshalSegmentToJSONWriter(*typed, &w)
		default:
			o.err = fmt.Errorf("cannot encode an object of type %T", o.model)
			return
		}
		if err := w.Error(); err != nil {
			o.err = fmt.Errorf("cannot encode object: %w", err)
			return
		}
		o.raw = w.Bytes()
	})
	return o.raw, o.err
}

func (o *modelObject) Item() (any, error) {
	return o.model, nil
}
