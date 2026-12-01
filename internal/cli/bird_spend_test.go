package cli

import (
	"path/filepath"
	"testing"
)

func TestLedgerAndBudgetGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	for _, c := range []float64{1.5, 2.0, 0} {
		if err := appendLedger(path, spendEntry{Run: "r", Kind: "case", CostUSD: c}); err != nil {
			t.Fatal(err)
		}
	}
	total, err := ledgerTotal(path)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3.5 {
		t.Fatalf("ledger total = %v, want 3.5", total)
	}

	session := 1.0
	g := budgetGuard{budget: 5, atStart: total, sessionUSD: func() float64 { return session }}
	if !g.allow(0.4) {
		t.Fatal("4.5 + 0.4 should fit in 5")
	}
	if g.allow(0.6) {
		t.Fatal("4.5 + 0.6 should exceed 5")
	}
	if !(budgetGuard{budget: 0, sessionUSD: func() float64 { return 99 }}).allow(1) {
		t.Fatal("budget 0 means no limit")
	}
}

func TestSameIDsIgnoresOrder(t *testing.T) {
	if !sameIDs([]int{3, 1, 2}, []int{1, 2, 3}) || sameIDs([]int{1, 2}, []int{1, 3}) {
		t.Fatal("sameIDs is wrong")
	}
}
