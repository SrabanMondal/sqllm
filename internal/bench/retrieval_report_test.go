package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRetrievalReport prints the table-retrieval metrics of a bird-eval
// results file (records/2026-12-19-retrieval-metrics.md). It reads which
// tables each query touches with SQLite's authorizer (SnowTablesRead works on
// any SQLite file), so it costs nothing. Run it with:
//
//	SQLLM_RESULTS=records/data/<run>.jsonl SQLLM_DBROOT=<folder with <db>/<db>.sqlite> \
//	  go test ./internal/bench -run RetrievalReport -v
//
// Metrics: start-context recall (gold tables present in the routed start
// context), final-SQL table recall and precision against the gold SQL's
// tables, the share using all / exactly the gold tables, and accuracy split by
// whether the start context held every gold table.
func TestRetrievalReport(t *testing.T) {
	results := os.Getenv("SQLLM_RESULTS")
	dbRoot := os.Getenv("SQLLM_DBROOT")
	if results == "" || dbRoot == "" {
		t.Skip("set SQLLM_RESULTS and SQLLM_DBROOT to run")
	}
	f, err := os.Open(results)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	var n, goldFail, predFail, ctxFull, sqlFull, sqlExact int
	var ctxRecall, ctxPrec, sqlRecall, sqlPrec, retrieved, goldN float64
	var correctFull, nFull, correctPartial, nPartial int
	for sc.Scan() {
		var r struct {
			QID       int      `json:"question_id"`
			DB        string   `json:"db_id"`
			Status    string   `json:"status"`
			Gold      string   `json:"gold_sql"`
			Pred      string   `json:"pred_sql"`
			Retrieved []string `json:"retrieved_tables"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		path := filepath.Join(dbRoot, r.DB, r.DB+".sqlite")
		gold, fromText, err := SnowTablesRead(path, r.Gold)
		if err != nil || fromText || len(gold) == 0 {
			goldFail++
			continue
		}
		n++
		g := map[string]bool{}
		for _, x := range gold {
			g[x] = true
		}
		goldN += float64(len(gold))
		// start context
		hit := 0
		for _, x := range r.Retrieved {
			if g[strings.ToLower(x)] {
				hit++
			}
		}
		retrieved += float64(len(r.Retrieved))
		cr := float64(hit) / float64(len(gold))
		ctxRecall += cr
		if len(r.Retrieved) > 0 {
			ctxPrec += float64(hit) / float64(len(r.Retrieved))
		}
		if hit == len(gold) {
			ctxFull++
			nFull++
			if r.Status == "correct" {
				correctFull++
			}
		} else {
			nPartial++
			if r.Status == "correct" {
				correctPartial++
			}
		}
		// final SQL
		pred, pText, err := SnowTablesRead(path, r.Pred)
		if err != nil || pText {
			predFail++
		}
		ph := 0
		for _, x := range pred {
			if g[x] {
				ph++
			}
		}
		sqlRecall += float64(ph) / float64(len(gold))
		if len(pred) > 0 {
			sqlPrec += float64(ph) / float64(len(pred))
		}
		if ph == len(gold) {
			sqlFull++
			if len(pred) == len(gold) {
				sqlExact++
			}
		}
	}
	pct := func(x float64) string { return fmt.Sprintf("%.1f%%", 100*x/float64(n)) }
	t.Logf("cases %d (gold SQL unreadable %d; predicted SQL read by name %d)", n, goldFail, predFail)
	t.Logf("gold tables per question avg %.2f; start-context tables avg %.1f", goldN/float64(n), retrieved/float64(n))
	t.Logf("START CONTEXT: recall %s, all gold tables present %s, precision %s", pct(ctxRecall), pct(float64(ctxFull)), pct(ctxPrec))
	t.Logf("FINAL SQL: table recall %s, precision %s, all gold tables used %s, exact table set %s", pct(sqlRecall), pct(sqlPrec), pct(float64(sqlFull)), pct(float64(sqlExact)))
	t.Logf("ACCURACY: with all gold tables in start context %d/%d = %.1f%%; with some missing %d/%d", correctFull, nFull, 100*float64(correctFull)/float64(max(nFull, 1)), correctPartial, nPartial)
}
