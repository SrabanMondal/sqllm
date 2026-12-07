package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrBudget is returned by Ledger.Reserve when the day's cap would be passed.
var ErrBudget = errors.New("daily budget reached")

// ledgerEntry is one line of the JSONL ledger: the real cost of one question.
type ledgerEntry struct {
	Time    time.Time `json:"time"`
	Day     string    `json:"day"` // UTC day, YYYY-MM-DD
	CostUSD float64   `json:"cost_usd"`
}

// Ledger is the daily spend cap. Spending is kept per UTC day in an
// append-only JSONL file, so the cap holds across restarts. Before a question
// a reservation holds the most it may cost; after it, Commit records the real
// cost and frees the reservation. Safe for concurrent use.
type Ledger struct {
	mu       sync.Mutex
	path     string
	capUSD   float64
	now      func() time.Time
	day      string
	spent    float64 // committed spend of day
	reserved float64 // held by running questions
}

// OpenLedger reads the ledger at path (created when missing) and sums
// today's spend. now is the clock (nil means time.Now).
func OpenLedger(path string, capUSD float64, now func() time.Time) (*Ledger, error) {
	if now == nil {
		now = time.Now
	}
	l := &Ledger{path: path, capUSD: capUSD, now: now}
	l.day = dayOf(now())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger directory: %w", err)
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e ledgerEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue // a torn last line must not stop the server
		}
		if e.Day == l.day {
			l.spent += e.CostUSD
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read ledger: %w", err)
	}
	return l, nil
}

func dayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }

// rollover starts a new day's count when the UTC day changed. Caller holds mu.
func (l *Ledger) rollover() {
	if d := dayOf(l.now()); d != l.day {
		l.day, l.spent = d, 0
	}
}

// Status returns today's committed spend and the cap.
func (l *Ledger) Status() (spentUSD, capUSD float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	return l.spent, l.capUSD
}

// Reservation is money held for one running question.
type Reservation struct {
	l      *Ledger
	amount float64
	once   sync.Once
}

// Reserve holds amount for one question, or returns ErrBudget when today's
// spend plus every reservation plus amount would pass the cap.
func (l *Ledger) Reserve(amount float64) (*Reservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	if l.spent+l.reserved+amount > l.capUSD+1e-12 {
		return nil, ErrBudget
	}
	l.reserved += amount
	return &Reservation{l: l, amount: amount}, nil
}

// Commit records the question's real cost and frees the reservation. Only
// the first call counts.
func (r *Reservation) Commit(costUSD float64) error {
	var err error
	r.once.Do(func() { err = r.l.commit(r.amount, costUSD) })
	return err
}

func (l *Ledger) commit(reserved, cost float64) error {
	if cost < 0 {
		cost = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reserved -= reserved
	if l.reserved < 0 {
		l.reserved = 0
	}
	l.rollover()
	l.spent += cost
	if cost == 0 {
		return nil
	}
	now := l.now()
	line, err := json.Marshal(ledgerEntry{Time: now.UTC(), Day: dayOf(now), CostUSD: cost})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("write ledger: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("write ledger: %w", err)
	}
	return f.Close()
}
