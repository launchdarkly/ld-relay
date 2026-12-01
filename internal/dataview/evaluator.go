package dataview

import (
	"log/slog"

	ldeval "github.com/launchdarkly/go-server-sdk-evaluation/v3"
	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldmodel"
)

// NewEvaluatorDataProvider returns the data provider that an evaluator uses to read flags and
// segments from a view.
//
// The evaluator calls the provider for each flag it evaluates, and for each prerequisite and
// segment that the flag refers to. A missing item, a tombstone, and an item that does not parse
// all read as absent. The evaluator then uses its normal result for a missing item.
func NewEvaluatorDataProvider(view View, logger *slog.Logger) ldeval.DataProvider {
	return evaluatorDataProvider{view: view, logger: logger}
}

type evaluatorDataProvider struct {
	view   View
	logger *slog.Logger
}

func (p evaluatorDataProvider) GetFeatureFlag(key string) *ldmodel.FeatureFlag {
	item, ok := p.get(KindFlag, key)
	if !ok {
		return nil
	}
	flag, err := item.Flag()
	if err != nil {
		p.logger.Error("cannot parse flag for evaluation", "error", err)
		return nil
	}
	return flag
}

func (p evaluatorDataProvider) GetSegment(key string) *ldmodel.Segment {
	item, ok := p.get(KindSegment, key)
	if !ok {
		return nil
	}
	segment, err := item.Segment()
	if err != nil {
		p.logger.Error("cannot parse segment for evaluation", "error", err)
		return nil
	}
	return segment
}

func (p evaluatorDataProvider) get(kind Kind, key string) (Item, bool) {
	item, found, err := p.view.Get(kind, key)
	if err != nil {
		p.logger.Error("cannot read item for evaluation", "kind", kind, "key", key, "error", err)
		return Item{}, false
	}
	return item, found && !item.Deleted
}
