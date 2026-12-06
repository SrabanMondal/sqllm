package llm

import (
	"math"
	"testing"
)

func TestEstimateCostLongContextTier(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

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
