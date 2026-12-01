package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// spendEntry is one line of the spend ledger: a JSONL file shared by every
// eval run, so a budget holds across many small runs, not just one.
type spendEntry struct {
	Time    string  `json:"time"`
	Run     string  `json:"run"`
	Kind    string  `json:"kind"` // case | batch
	Model   string  `json:"model"`
	CostUSD float64 `json:"cost_usd"`
	Note    string  `json:"note,omitempty"`
}

func ledgerTotal(path string) (float64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()

	total := 0.0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var e spendEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		total += e.CostUSD
	}
	return total, scanner.Err()
}

func appendLedger(path string, e spendEntry) error {
	if e.CostUSD == 0 {
		return nil
	}
	if e.Time == "" {
		e.Time = time.Now().Format(time.RFC3339)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open spend ledger: %w", err)
	}
	defer f.Close()
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

// budgetGuard stops a run before the shared ledger passes the budget.
type budgetGuard struct {
	budget     float64
	atStart    float64 // ledger total when this run started
	sessionUSD func() float64
}

func (g budgetGuard) spent() float64 { return g.atStart + g.sessionUSD() }

// allow reports whether spending about `next` more dollars stays in budget.
// A budget of 0 or less means no limit.
func (g budgetGuard) allow(next float64) bool {
	if g.budget <= 0 {
		return true
	}
	return g.spent()+next <= g.budget
}
