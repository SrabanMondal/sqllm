package llm

import (
	"strings"
	"sync"
)

// Prices in USD per million tokens (input, output) for one request. Batch
// requests cost half. Models not listed use a registered Price (RegisterPrice,
// from a profile's pricing block) or are counted as $0. Check current prices at
// https://platform.claude.com/docs/en/about-claude/pricing before relying on these.
var modelPrices = map[string][2]float64{
	"claude-haiku-5-5":  {0.10, 0.50},
	"claude-sonnet-5-5": {2.00, 10.00},
	"claude-opus-5-5":   {4.00, 20.00},
}

// Prompt-caching multipliers on the input price: reading a cached prefix
// costs 0.1x, writing one (5-minute ephemeral cache) costs 1.25x.
const (
	cacheReadMultiplier  = 0.10
	cacheWriteMultiplier = 1.25
)

// longContext is a higher price that applies to the whole request when its
// input passes a token threshold. Haiku 5.5: prompts over 100K tokens cost
// $0.50 / $2.50 per million.
type longContext struct {
	above   int64
	in, out float64
}

var longContextPrices = map[string]longContext{
	"claude-haiku-5-5": {above: 100_000, in: 0.50, out: 2.50},
}

// Price is a model's price in USD per million tokens, for models outside the
// built-in table (set from a profile's pricing block). CachedInputPerMTok
// prices cache reads; cache writes are priced as input.
type Price struct {
	InputPerMTok       float64
	OutputPerMTok      float64
	CachedInputPerMTok float64
}

// Cost prices usage. The price has no tiers, so u may be the sum of many
// requests.
func (p Price) Cost(u Usage) float64 {
	return (float64(u.InputTokens)*p.InputPerMTok +
		float64(u.CacheReadTokens)*p.CachedInputPerMTok +
		float64(u.CacheWriteTokens)*p.InputPerMTok +
		float64(u.OutputTokens)*p.OutputPerMTok) / 1e6
}

var (
	customMu     sync.RWMutex
	customPrices = map[string]Price{}
)

// RegisterPrice sets the price of a model that is not in the built-in table.
// A built-in model keeps its built-in price. Safe for concurrent use.
func RegisterPrice(model string, p Price) {
	customMu.Lock()
	customPrices[strings.TrimSpace(model)] = p
	customMu.Unlock()
}

func customPrice(model string) (Price, bool) {
	customMu.RLock()
	defer customMu.RUnlock()
	p, ok := customPrices[strings.TrimSpace(model)]
	return p, ok
}

// HasBuiltinPrice reports whether model is in the built-in price table.
func HasBuiltinPrice(model string) bool {
	_, ok := modelPrices[strings.TrimSpace(model)]
	return ok
}

// PriceKnown reports whether model has a price, built in or registered. A
// spend cap cannot hold for a model whose price is unknown: its cost counts
// as $0.
func PriceKnown(model string) bool {
	_, _, ok := PriceFor(model)
	return ok
}

// PriceFor returns the per-million input and output price for a model: the
// built-in price, else a registered one.
func PriceFor(model string) (in, out float64, ok bool) {
	if p, ok := modelPrices[strings.TrimSpace(model)]; ok {
		return p[0], p[1], true
	}
	if p, ok := customPrice(model); ok {
		return p.InputPerMTok, p.OutputPerMTok, true
	}
	return 0, 0, false
}

// EstimateCost prices ONE request without prompt caching (batch = half
// price). The long-context tier depends on that request's input size, so
// never pass a sum of many requests here.
func EstimateCost(model string, inputTokens, outputTokens int64, batch bool) float64 {
	return EstimateUsageCost(model, Usage{InputTokens: inputTokens, OutputTokens: outputTokens}, batch)
}

// EstimateUsageCost prices ONE request from its usage. Cache reads cost 0.1x
// and cache writes 1.25x the input price. The long-context tier is chosen by
// the request's total input (uncached + cache read + cache write).
//
// A model outside the built-in table uses its registered Price (no long
// context tier) and costs 0 when it has none.
func EstimateUsageCost(model string, u Usage, batch bool) float64 {
	p, ok := modelPrices[strings.TrimSpace(model)]
	if !ok {
		cp, ok := customPrice(model)
		if !ok {
			return 0
		}
		c := cp.Cost(u)
		if batch {
			c /= 2
		}
		return c
	}
	in, out := p[0], p[1]
	if lc, ok := longContextPrices[strings.TrimSpace(model)]; ok && u.TotalInput() > lc.above {
		in, out = lc.in, lc.out
	}
	c := (float64(u.InputTokens)*in +
		float64(u.CacheReadTokens)*in*cacheReadMultiplier +
		float64(u.CacheWriteTokens)*in*cacheWriteMultiplier +
		float64(u.OutputTokens)*out) / 1e6
	if batch {
		c /= 2
	}
	return c
}
