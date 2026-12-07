package llm

import (
	"math"
	"sync"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestEstimateCostLongContextTier(t *testing.T) {
	// 50K in, 1K out at base Haiku rates: 0.05*0.10 + 0.001*0.50
	if got := EstimateCost("claude-haiku-5-5", 50_000, 1_000, false); !near(got, 0.0055) {
		t.Errorf("base tier = %v, want 0.0055", got)
	}
	// 180K in, 1K out: over 100K, so 0.18*0.50 + 0.001*2.50 = 0.0925
	if got := EstimateCost("claude-haiku-5-5", 180_000, 1_000, false); !near(got, 0.0925) {
		t.Errorf("long-context tier = %v, want 0.0925", got)
	}
	// batch halves it
	if got := EstimateCost("claude-haiku-5-5", 180_000, 1_000, true); !near(got, 0.04625) {
		t.Errorf("long-context batch = %v, want 0.04625", got)
	}
	if got := EstimateCost("unknown-free-model", 1e6, 1e6, false); got != 0 {
		t.Errorf("unknown model should cost 0, got %v", got)
	}
}

func TestEstimateUsageCostCaching(t *testing.T) {
	// Sonnet $2/M in, $10/M out. 1M uncached + 1M cache read + 1M cache write
	// + 1M out = 2 + 0.2 + 2.5 + 10 = 14.7
	u := Usage{InputTokens: 1e6, CacheReadTokens: 1e6, CacheWriteTokens: 1e6, OutputTokens: 1e6}
	if got := EstimateUsageCost("claude-sonnet-5-5", u, false); !near(got, 14.7) {
		t.Errorf("cached sonnet = %v, want 14.7", got)
	}
	if got := EstimateUsageCost("claude-sonnet-5-5", u, true); !near(got, 7.35) {
		t.Errorf("cached sonnet batch = %v, want 7.35", got)
	}
	// Cache read alone: 0.1x input.
	if got := EstimateUsageCost("claude-sonnet-5-5", Usage{CacheReadTokens: 1e6}, false); !near(got, 0.2) {
		t.Errorf("cache read = %v, want 0.2", got)
	}
	// Cache write alone: 1.25x input.
	if got := EstimateUsageCost("claude-sonnet-5-5", Usage{CacheWriteTokens: 1e6}, false); !near(got, 2.5) {
		t.Errorf("cache write = %v, want 2.5", got)
	}
}

func TestLongContextTierCountsCachedInput(t *testing.T) {
	// Haiku: 10K uncached + 95K cache read = 105K total input, over 100K, so
	// the long-context rates ($0.50 / $2.50) apply to every part:
	// 0.01*0.50 + 0.095*0.50*0.1 + 0.001*2.50 = 0.005 + 0.00475 + 0.0025
	u := Usage{InputTokens: 10_000, CacheReadTokens: 95_000, OutputTokens: 1_000}
	if got := EstimateUsageCost("claude-haiku-5-5", u, false); !near(got, 0.01225) {
		t.Errorf("long-context with cache = %v, want 0.01225", got)
	}
	// 10K uncached + 85K cache write = 95K: base tier.
	// 0.01*0.10 + 0.085*0.10*1.25 + 0.001*0.50 = 0.001 + 0.010625 + 0.0005
	u = Usage{InputTokens: 10_000, CacheWriteTokens: 85_000, OutputTokens: 1_000}
	if got := EstimateUsageCost("claude-haiku-5-5", u, false); !near(got, 0.012125) {
		t.Errorf("base tier with cache write = %v, want 0.012125", got)
	}
}

func TestRegisteredPriceFallbackAndPriceKnown(t *testing.T) {
	const model = "test-registered-model-d2"
	if PriceKnown(model) || EstimateUsageCost(model, Usage{InputTokens: 1e6}, false) != 0 {
		t.Fatal("unregistered model must be unknown and free")
	}
	if !PriceKnown("claude-haiku-5-5") {
		t.Error("built-in model must be known")
	}

	RegisterPrice(model, Price{InputPerMTok: 0.30, OutputPerMTok: 2.50, CachedInputPerMTok: 0.03})
	if !PriceKnown(model) {
		t.Fatal("registered model must be known")
	}
	u := Usage{InputTokens: 1e6, CacheReadTokens: 1e6, CacheWriteTokens: 1e6, OutputTokens: 1e6}
	if got := EstimateUsageCost(model, u, false); !near(got, 0.30+0.03+0.30+2.50) {
		t.Errorf("registered cost = %v", got)
	}
	if got := EstimateUsageCost(model, u, true); !near(got, (0.30+0.03+0.30+2.50)/2) {
		t.Errorf("registered batch cost = %v", got)
	}
	m := NewMeter()
	m.Record(" "+model+" ", Usage{OutputTokens: 1e6}, false)
	if !near(m.CostUSD(), 2.50) {
		t.Errorf("meter cost = %v", m.CostUSD())
	}

	// A built-in model keeps its built-in price.
	RegisterPrice("claude-haiku-5-5", Price{InputPerMTok: 100, OutputPerMTok: 100})
	if got := EstimateCost("claude-haiku-5-5", 50_000, 1_000, false); !near(got, 0.0055) {
		t.Errorf("built-in price overridden: %v", got)
	}
}

func TestMeterIsConcurrencySafeAndIndependent(t *testing.T) {
	m := NewMeter()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.CountRequest()
			m.Record("claude-haiku-5-5", Usage{InputTokens: 1000, OutputTokens: 100}, false)
		}()
	}
	wg.Wait()
	if m.Requests() != 50 {
		t.Errorf("requests = %d", m.Requests())
	}
	if u := m.Usage(); u.InputTokens != 50_000 || u.OutputTokens != 5_000 {
		t.Errorf("usage = %+v", u)
	}
	if !near(m.CostUSD(), 50*EstimateCost("claude-haiku-5-5", 1000, 100, false)) {
		t.Errorf("cost = %v", m.CostUSD())
	}
	if other := NewMeter(); other.Requests() != 0 || other.CostUSD() != 0 {
		t.Error("a new meter must start empty")
	}
}

func TestPacerSpacesRequests(t *testing.T) {
	p := NewPacer(3600 * 20) // one request per 50ms
	start := time.Now()
	p.Wait()
	p.Wait()
	p.Wait()
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Errorf("3 paced requests took %v, want >= ~100ms", elapsed)
	}
	var nilPacer *Pacer
	nilPacer.Wait() // must not panic or block
}
