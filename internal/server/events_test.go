package server

import "testing"

func usd(v float64) *float64 { return &v }

func TestAddSpendSumsProviders(t *testing.T) {
	var total DoneData
	total.addSpend(DoneData{}) // refused before any model call
	total.addSpend(DoneData{InputTokens: 100, CachedInputTokens: 40, OutputTokens: 10, ListCostUSD: usd(0.25)})
	total.addSpend(DoneData{InputTokens: 200, OutputTokens: 20, ListCostUSD: usd(0.5)})
	total.addSpend(DoneData{}) // no tokens, so its missing price does not matter
	if total.InputTokens != 300 || total.CachedInputTokens != 40 || total.OutputTokens != 30 || total.ListCostUSD == nil || *total.ListCostUSD != 0.75 {
		t.Fatalf("total = %+v", total)
	}
	// One unpriced provider makes the sum unknown, and it stays unknown.
	total.addSpend(DoneData{InputTokens: 1})
	total.addSpend(DoneData{InputTokens: 1, ListCostUSD: usd(1)})
	if total.ListCostUSD != nil {
		t.Fatalf("list cost = %v, want unknown", *total.ListCostUSD)
	}
}
