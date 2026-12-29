package dataapi

import (
	"math"
	"testing"
)

func TestTwiceMinimumWholeDouble(t *testing.T) {
	for _, source := range twiceSources() {
		t.Run(source.name, func(t *testing.T) {
			check := source.rule(t, "LIST.toSet().size() == 1")
			for _, n := range []int64{math.MinInt64, math.MinInt64 + 1} {
				got := check.ask(t, source.ask([]any{n, float64(math.MinInt64)}))
				if got != (n == math.MinInt64) {
					t.Errorf("one distinct value for %d and double(-2^63): got %v", n, got)
				}
			}
		})
	}
}
