package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLedgerSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "ledger.jsonl")
	now := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	l, err := OpenLedger(path, 0.10, clock)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []float64{0.03, 0.02} {
		r, err := l.Reserve(0.02)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Commit(c); err != nil {
			t.Fatal(err)
		}
	}
	if spent, _ := l.Status(); spent < 0.0499 || spent > 0.0501 {
		t.Fatalf("spent = %v", spent)
	}

	// A torn last line (crash mid-write) is skipped.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"time":"2026-12-07T23:00:00Z","day":"2026-`)
	f.Close()

	re, err := OpenLedger(path, 0.10, clock)
	if err != nil {
		t.Fatal(err)
	}
	if spent, capUSD := re.Status(); spent < 0.0499 || spent > 0.0501 || capUSD != 0.10 {
		t.Fatalf("after restart spent = %v, cap = %v", spent, capUSD)
	}
	// 0.05 spent + 0.02 + 0.02 fits; a third reservation would pass 0.10.
	r1, err1 := re.Reserve(0.02)
	_, err2 := re.Reserve(0.02)
	if err1 != nil || err2 != nil {
		t.Fatalf("reservations: %v %v", err1, err2)
	}
	if _, err := re.Reserve(0.02); !errors.Is(err, ErrBudget) {
		t.Fatalf("third reservation: %v", err)
	}
	// Committing below the reserve frees the difference.
	_ = r1.Commit(0.001)
	_ = r1.Commit(5) // second commit is ignored
	if _, err := re.Reserve(0.02); err != nil {
		t.Fatalf("after commit: %v", err)
	}

	// Next UTC day: a fresh budget, in memory and after a restart.
	now = now.Add(2 * time.Hour)
	if spent, _ := re.Status(); spent != 0 {
		t.Errorf("new day spent = %v", spent)
	}
	next, err := OpenLedger(path, 0.10, clock)
	if err != nil {
		t.Fatal(err)
	}
	if spent, _ := next.Status(); spent != 0 {
		t.Errorf("new day after restart spent = %v", spent)
	}
}
