// Package dataview defines what relay's serving code reads: one credential's view of its
// environment's flags and segments.
//
// The streams, the polling and evaluation endpoints, and event forwarding read data only through
// a View. A View does not depend on where the data came from. Relay's own store, an offline
// archive, or a persistent store can supply one. An SDK client is not necessary.
package dataview

import (
	"fmt"

	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
)

// Kind identifies the type of an object. The values are the object kinds of the FDv2 protocol.
type Kind string

// The kinds that relay can parse.
const (
	KindFlag    Kind = "flag"
	KindSegment Kind = "segment"
)

// Selector identifies the state of a data set, so that a client can ask for changes since that
// state. The zero value is an undefined selector.
type Selector struct {
	State   string
	Version int
}

// Defined reports whether the selector names a state. An undefined selector is different from
// an empty data set: it means that the source cannot name the state of its data.
func (s Selector) Defined() bool {
	return s.State != ""
}

// Object is the content of one flag or segment.
//
// The serialized form and the parsed form are both shared with every other reader of the same
// object. Callers must treat both as read-only.
type Object interface {
	// Bytes returns the object's JSON. It returns an error if the object cannot be encoded.
	Bytes() ([]byte, error)

	// Item returns the object as an *ldmodel.FeatureFlag or an *ldmodel.Segment. It returns nil
	// with no error for a kind that relay does not parse. It returns an error for JSON that the
	// model cannot parse.
	Item() (any, error)
}

// Item is one object in a view, or one change in an Update.
type Item struct {
	Kind Kind
	Key  string

	// Version is the object's own version, which downstream stores compare.
	Version int

	// Deleted is true for a change that removes the object. Only an Update contains such
	// changes. A deleted item has no Object.
	Deleted bool

	Object Object
}

// Flag returns the item's parsed flag. It returns nil for a deleted item or for an item that is
// not a flag.
func (i Item) Flag() (*ldmodel.FeatureFlag, error) {
	model, err := i.model()
	if err != nil {
		return nil, err
	}
	flag, _ := model.(*ldmodel.FeatureFlag)
	return flag, nil
}

// Segment returns the item's parsed segment. It returns nil for a deleted item or for an item
// that is not a segment.
func (i Item) Segment() (*ldmodel.Segment, error) {
	model, err := i.model()
	if err != nil {
		return nil, err
	}
	segment, _ := model.(*ldmodel.Segment)
	return segment, nil
}

func (i Item) model() (any, error) {
	if i.Deleted || i.Object == nil {
		return nil, nil
	}
	model, err := i.Object.Item()
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", i.Kind, i.Key, err)
	}
	return model, nil
}

// Snapshot is a whole view at one time. It contains only the objects that exist.
type Snapshot struct {
	Selector Selector
	Flags    []Item
	Segments []Item
}

// Intent tells a consumer how to apply an Update.
type Intent int

const (
	// IntentFull replaces all of the consumer's data with the update's changes.
	IntentFull Intent = iota + 1

	// IntentChanges applies the update's changes to the consumer's data.
	IntentChanges
)

// Update is a set of changes to a view, in order. It is complete: a source sends an update only
// after it has received all of it. A consumer applies an update as it is given. A full update
// replaces all data, so it contains no deleted items.
type Update struct {
	Intent   Intent
	Selector Selector
	Changes  []Item
}

// View is one credential's view of its environment's data.
//
// A View exists before it holds data. Until then, Initialized returns false, and reads return
// no items. Thus, the serving code does not need a separate check for missing data.
type View interface {
	// Initialized reports whether the view holds a complete data set.
	Initialized() bool

	// Snapshot returns every item in the view, and the selector of that data set.
	Snapshot() (Snapshot, error)

	// Get returns one item. The boolean is false when the view does not contain the object.
	Get(kind Kind, key string) (Item, bool, error)

	// All returns every item of one kind.
	All(kind Kind) ([]Item, error)

	// Omit reports an item that a consumer leaves out because it cannot use the item. The
	// consumer still serves the other items. Omit logs the failure and counts it in a metric.
	Omit(item Item, failure Failure, err error)
}

// Failure tells what a consumer could not do with an object.
type Failure string

const (
	// FailureEncode is a failure to get the JSON of an object.
	FailureEncode Failure = "encode"

	// FailureParse is a failure to parse the JSON of an object into a flag or a segment.
	FailureParse Failure = "parse"
)

// OmitFunc receives each item that a consumer of a view leaves out. See View.Omit.
type OmitFunc func(item Item, failure Failure, err error)
