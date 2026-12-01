package streams

import (
	"fmt"
	"testing"

	"github.com/launchdarkly/ld-relay/v9/internal/dataview"

	"github.com/launchdarkly/go-server-sdk-evaluation/v3/ldbuilders"
)

var benchmarkStringResult string // prevents computations from being optimized out of existence

func BenchmarkSerializePutEventWithManyFlags(b *testing.B) {
	allData := makeLargePutDataSet()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		event := MakeServerSidePutEvent(allData, noOmit)
		benchmarkStringResult = event.Data()
	}
}

// Mirrors the work done by serializeBasisV2 for a full data transfer: the items of a snapshot
// become SSE events.
func BenchmarkMakeEventsForSetBasisWithManyFlags(b *testing.B) {
	allData := makeLargePutDataSet()
	selector := dataview.Selector{State: "benchmark-state", Version: 1}
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		events := MakeEventsForSetBasis(allData, selector, noOmit)
		for _, event := range events {
			benchmarkStringResult = event.Data()
		}
	}
}

func makeLargePutDataSet() []dataview.Item {
	numFlags := 50
	numRules := 20
	numTargets := 2
	numUsersInTarget := 20
	var allData []dataview.Item

	for i := 0; i < numFlags; i++ {
		fb := ldbuilders.NewFlagBuilder(fmt.Sprintf("flag%d", i)).Version(1).On(true)
		for r := 0; r < numRules; r++ {
			rule := ldbuilders.NewRuleBuilder().ID(fmt.Sprintf("rule%d", r))
			fb.AddRule(rule)
		}
		for t := 0; t < numTargets; t++ {
			var userKeys []string
			for u := 0; u < numUsersInTarget; u++ {
				userKeys = append(userKeys, fmt.Sprintf("user%d", u))
			}
			fb.AddTarget(t, userKeys...)
		}
		allData = append(allData, flagItem(fb.Build()))
	}

	return allData
}
