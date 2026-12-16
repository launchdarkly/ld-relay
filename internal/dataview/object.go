package dataview

import (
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

// WriteJSON writes the JSON of the object to w. The JSON is the same as Bytes returns. A model
// object encodes its model directly into w and keeps no copy. Thus a payload of many objects
// costs one copy of the JSON, not one more buffer for each object.
func WriteJSON(w *jwriter.Writer, object Object) {
	if model, ok := object.(*modelObject); ok {
		model.encode(w)
		return
	}
	w.Raw(object.Bytes())
}

// newModelObject returns an Object for a model that is already parsed. Bytes serializes the
// model when a caller first asks for the JSON, and keeps the result. WriteJSON encodes the model
// each time and keeps nothing. The boolean is false if the model is not an *ldmodel.FeatureFlag
// or an *ldmodel.Segment.
func newModelObject(model any) (Object, bool) {
	var encode func(w *jwriter.Writer)
	switch typed := model.(type) {
	case *ldmodel.FeatureFlag:
		encode = func(w *jwriter.Writer) { ldmodel.MarshalFeatureFlagToJSONWriter(*typed, w) }
	case *ldmodel.Segment:
		encode = func(w *jwriter.Writer) { ldmodel.MarshalSegmentToJSONWriter(*typed, w) }
	default:
		return nil, false
	}
	return &modelObject{model: model, encode: encode}, true
}

type modelObject struct {
	model  any
	encode func(w *jwriter.Writer)

	once sync.Once
	raw  []byte
}

// Bytes cannot fail. The writer writes to memory, so it has no destination that can fail, and
// the model encoders do not record errors.
func (o *modelObject) Bytes() []byte {
	o.once.Do(func() {
		w := jwriter.NewWriter()
		o.encode(&w)
		o.raw = w.Bytes()
	})
	return o.raw
}

func (o *modelObject) Item() (any, error) {
	return o.model, nil
}
