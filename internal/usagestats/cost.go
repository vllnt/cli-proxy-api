package usagestats

import (
	"math"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// price is one compiled price row, in USD per token.
type price struct {
	pattern                              string
	input, output, cacheWrite, cacheRead float64
}

// weights scale each token class for the weighted quota share.
type weights struct{ input, output, cacheWrite, cacheRead float64 }

func compilePrices(rows []config.UsageStatsPrice) []price {
	out := make([]price, 0, len(rows))
	for _, r := range rows {
		pattern := strings.ToLower(strings.TrimSpace(r.Model))
		if pattern == "" {
			continue
		}
		out = append(out, price{
			pattern:    pattern,
			input:      sanitize(r.Input) / 1e6,
			output:     sanitize(r.Output) / 1e6,
			cacheWrite: sanitize(r.CacheWrite) / 1e6,
			cacheRead:  sanitize(r.CacheRead) / 1e6,
		})
	}
	return out
}

func compileWeights(w config.APIKeyBudgetWeights) weights {
	in, out, cw, cr := w.Resolved()
	return weights{input: sanitize(in), output: sanitize(out), cacheWrite: sanitize(cw), cacheRead: sanitize(cr)}
}

func sanitize(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

// matchPrice returns the first price whose pattern matches the model, as written or without its
// first "prefix/" segment, or nil when the model is unpriced.
func matchPrice(prices []price, model string) *price {
	bare := ""
	if i := strings.IndexByte(model, '/'); i >= 0 && i+1 < len(model) {
		bare = model[i+1:]
	}
	for i := range prices {
		if util.MatchWildcard(prices[i].pattern, model) || (bare != "" && util.MatchWildcard(prices[i].pattern, bare)) {
			return &prices[i]
		}
	}
	return nil
}

// pricer computes cost and weighted tokens for counters. It memoizes the price per model and is
// used by one query at a time.
type pricer struct {
	prices  []price
	weights weights
	memo    map[string]*price
}

func newPricer(prices []price, w weights) *pricer {
	return &pricer{prices: prices, weights: w, memo: make(map[string]*price)}
}

func (p *pricer) priceFor(model []byte) (*price, bool) {
	if pr, ok := p.memo[string(model)]; ok {
		return pr, pr != nil
	}
	pr := matchPrice(p.prices, string(model))
	p.memo[string(model)] = pr
	return pr, pr != nil
}

// weighted returns the weighted tokens of c. Unclassified tokens count at weight 1, as in budgets.
func (p *pricer) weighted(c *Counters) float64 {
	w := p.weights
	return float64(c.InputTokens)*w.input + float64(c.OutputTokens)*w.output +
		float64(c.CacheWriteTokens)*w.cacheWrite + float64(c.CacheReadTokens)*w.cacheRead +
		float64(c.UnclassifiedTokens)
}

// cost returns the estimated USD cost of c for the model, and false when the model has no price.
// Unclassified tokens are charged at the input price.
func (p *pricer) cost(model []byte, c *Counters) (float64, bool) {
	pr, ok := p.priceFor(model)
	if !ok {
		return 0, false
	}
	return float64(c.InputTokens+c.UnclassifiedTokens)*pr.input + float64(c.OutputTokens)*pr.output +
		float64(c.CacheWriteTokens)*pr.cacheWrite + float64(c.CacheReadTokens)*pr.cacheRead, true
}
