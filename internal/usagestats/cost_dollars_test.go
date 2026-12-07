package usagestats

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// TestCostDollarsPerTokenClass pins the dollar contribution of every token class, cache read and
// cache write included, for prices given in USD per 1M tokens.
func TestCostDollarsPerTokenClass(t *testing.T) {
	prices := compilePrices([]config.UsageStatsPrice{
		{Model: "model-pro-*", Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3},
	})
	pr := matchPrice(prices, "model-pro-1")
	if pr == nil {
		t.Fatal("model-pro-1 must be priced")
	}
	for _, tc := range []struct {
		name string
		c    Counters
		want float64
	}{
		{"input", Counters{InputTokens: 1_000_000}, 3},
		{"output", Counters{OutputTokens: 1_000_000}, 15},
		{"cache write", Counters{CacheWriteTokens: 1_000_000}, 3.75},
		{"cache read", Counters{CacheReadTokens: 1_000_000}, 0.3},
		{"unclassified at input price", Counters{UnclassifiedTokens: 1_000_000}, 3},
		{"mixed", Counters{InputTokens: 1000, OutputTokens: 100, CacheWriteTokens: 400, CacheReadTokens: 2000}, 0.003 + 0.0015 + 0.0015 + 0.0006},
	} {
		got, ok := cost(pr, &tc.c)
		if !ok || !approx(got, tc.want) {
			t.Errorf("%s: cost = %v (ok=%v), want %v", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := cost(matchPrice(prices, "unknown-model"), &Counters{InputTokens: 10}); ok {
		t.Error("an unpriced model must report ok=false")
	}
}
