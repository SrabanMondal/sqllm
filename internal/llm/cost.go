package llm

import (
	"strings"
	"sync"
)

// Prices in USD per million tokens (input, output) for one request. Batch
// requests cost half. Models not listed (for example free router models) are
// counted as $0. Check current prices at
// https://platform.claude.com/docs/en/about-claude/pricing before relying on these.
var modelPrices = map[string][2]float64{
	"claude-haiku-5-5":  {0.10, 0.50},
	"claude-sonnet-5-5": {2.00, 10.00},
	"claude-opus-5-5":   {4.00, 20.00},
}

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

var (
	costMu  sync.Mutex
	costUSD float64
)

// PriceFor returns the per-million input and output price for a model.
func PriceFor(model string) (in, out float64, ok bool) {
	p, ok := modelPrices[strings.TrimSpace(model)]
	return p[0], p[1], ok
}

// EstimateCost prices ONE request (batch = half price). The long-context
// tier depends on that request's input size, so never pass a sum of many
// requests here.
func EstimateCost(model string, inputTokens, outputTokens int64, batch bool) float64 {
	in, out, ok := PriceFor(model)
	if !ok {
		return 0
	}
	if lc, ok := longContextPrices[strings.TrimSpace(model)]; ok && inputTokens > lc.above {
		in, out = lc.in, lc.out
	}
	c := (float64(inputTokens)*in + float64(outputTokens)*out) / 1e6
	if batch {
		c /= 2
	}
	return c
}

func addCost(model string, inputTokens, outputTokens int64, batch bool) float64 {
	c := EstimateCost(model, inputTokens, outputTokens, batch)
	costMu.Lock()
	costUSD += c
	costMu.Unlock()
	return c
}

// CostUSD returns the estimated spend of this process so far.
func CostUSD() float64 {
	costMu.Lock()
	defer costMu.Unlock()
	return costUSD
}
