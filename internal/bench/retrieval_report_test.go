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
//
// Options: SQLLM_MODE keeps one mode of the file (agent, full_schema, ...).
// SQLLM_GOLD_TABLES is a gold-table list instead of gold SQL, one JSON object
// per line {"instance_id": "local002", "gold_tables": [...]} (Spider 2.0's
// methods/gold-tables/spider2-lite-gold-tables.jsonl); question IDs map to
// instance ids as bench.Spider2InstanceID does. A row without a start context
// (full_schema sends the whole schema) is left out of the start-context
// numbers.
func TestRetrievalReport(t *testing.T) {
	results := os.Getenv("SQLLM_RESULTS")
	dbRoot := os.Getenv("SQLLM_DBROOT")
	if results == "" || dbRoot == "" {
		t.Skip("set SQLLM_RESULTS and SQLLM_DBROOT to run")
	}
	mode := os.Getenv("SQLLM_MODE")
	goldList := map[string][]string{}
	if p := os.Getenv("SQLLM_GOLD_TABLES"); p != "" {
		gf, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		gs := bufio.NewScanner(gf)
		gs.Buffer(make([]byte, 1<<20), 1<<24)
		for gs.Scan() {
			var g struct {
				InstanceID string   `json:"instance_id"`
				GoldTables []string `json:"gold_tables"`
			}
			if json.Unmarshal(gs.Bytes(), &g) == nil {
				for _, x := range g.GoldTables {
					goldList[g.InstanceID] = append(goldList[g.InstanceID], strings.ToLower(x))
				}
			}
		}
		gf.Close()
	}
	f, err := os.Open(results)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	var n, nCtx, goldFail, predFail, ctxFull, sqlFull, sqlExact int
	var ctxRecall, ctxPrec, sqlRecall, sqlPrec, retrieved, goldN float64
	var correctFull, nFull, correctPartial, nPartial, correct, correctAllGold int
	for sc.Scan() {
		var r struct {
			QID       int      `json:"question_id"`
			DB        string   `json:"db_id"`
			Mode      string   `json:"mode"`
			Status    string   `json:"status"`
			Gold      string   `json:"gold_sql"`
			Pred      string   `json:"pred_sql"`
			Retrieved []string `json:"retrieved_tables"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || (mode != "" && r.Mode != mode) {
			continue
		}
		path := filepath.Join(dbRoot, r.DB, r.DB+".sqlite")
		var gold []string
		if len(goldList) > 0 {
			gold = goldList[Spider2InstanceID(fmt.Sprint(r.QID))]
		} else {
			var fromText bool
			gold, fromText, err = SnowTablesRead(path, r.Gold)
			if err != nil || fromText {
				gold = nil
			}
		}
		if len(gold) == 0 {
			goldFail++
			continue
		}
		n++
		if r.Status == "correct" {
			correct++
		}
		g := map[string]bool{}
		for _, x := range gold {
			g[x] = true
		}
		goldN += float64(len(gold))
		// start context (rows that had one)
		if len(r.Retrieved) > 0 {
			nCtx++
			hit := 0
			for _, x := range r.Retrieved {
				if g[strings.ToLower(x)] {
					hit++
				}
			}
			retrieved += float64(len(r.Retrieved))
			ctxRecall += float64(hit) / float64(len(gold))
			ctxPrec += float64(hit) / float64(len(r.Retrieved))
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
			if r.Status == "correct" {
				correctAllGold++
			}
		}
	}
	if n == 0 {
		t.Fatalf("no case with gold tables (%d without)", goldFail)
	}
	pct := func(x float64) string { return fmt.Sprintf("%.1f%%", 100*x/float64(n)) }
	pctCtx := func(x float64) string { return fmt.Sprintf("%.1f%%", 100*x/float64(max(nCtx, 1))) }
	t.Logf("cases %d, correct %d (no gold tables %d; predicted SQL read by name %d)", n, correct, goldFail, predFail)
	t.Logf("gold tables per question avg %.2f", goldN/float64(n))
	if nCtx > 0 {
		t.Logf("START CONTEXT (%d cases): tables avg %.1f, recall %s, all gold tables present %s, precision %s",
			nCtx, retrieved/float64(nCtx), pctCtx(ctxRecall), pctCtx(float64(ctxFull)), pctCtx(ctxPrec))
		t.Logf("ACCURACY: with all gold tables in start context %d/%d = %.1f%%; with some missing %d/%d",
			correctFull, nFull, 100*float64(correctFull)/float64(max(nFull, 1)), correctPartial, nPartial)
	}
	t.Logf("FINAL SQL: table recall %s, precision %s, all gold tables used %s, exact table set %s", pct(sqlRecall), pct(sqlPrec), pct(float64(sqlFull)), pct(float64(sqlExact)))
	t.Logf("CORRECT ANSWERS using every gold table: %d of %d", correctAllGold, correct)
}
