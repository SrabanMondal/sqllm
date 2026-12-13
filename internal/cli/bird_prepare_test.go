package cli

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/folder"
)

// prepTestDB writes a BIRD-style database with no foreign keys: one wide
// table (200 long column names), an orders table with column descriptions,
// and a few small tables.
func prepTestDB(t *testing.T) (bench.BIRD, string) {
	t.Helper()
	root := t.TempDir()
	dbRoot := filepath.Join(root, "dbs")
	if err := os.MkdirAll(filepath.Join(dbRoot, "shop", "database_description"), 0755); err != nil {
		t.Fatal(err)
	}
	w, err := sql.Open("sqlite3", filepath.Join(dbRoot, "shop", "shop.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for i := 0; i < 200; i++ {
		cols = append(cols, fmt.Sprintf("population_estimate_column_number_%03d REAL", i))
	}
	stmts := []string{
		"CREATE TABLE wide (" + strings.Join(cols, ", ") + ")",
		"CREATE TABLE orders (id INTEGER, status TEXT)",
		"INSERT INTO orders VALUES (1, 'paid'), (2, 'open')",
	}
	for _, n := range []string{"alpha", "beta", "gamma", "delta"} {
		stmts = append(stmts, "CREATE TABLE "+n+" (id INTEGER, label TEXT)")
	}
	// 24 more tables, each with its own columns (no family), so the schema
	// reaches the 30 tables auto mode needs before it groups with the LLM.
	for i := 0; i < 24; i++ {
		stmts = append(stmts, fmt.Sprintf("CREATE TABLE extra_%c (id INTEGER, note_%c TEXT)", 'a'+i, 'a'+i))
	}
	for _, s := range stmts {
		if _, err := w.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	csv := "original_column_name,column_name,column_description,data_format,value_description\nstatus,order status,state of the order,text,paid or open\n"
	if err := os.WriteFile(filepath.Join(dbRoot, "shop", "database_description", "orders.csv"), []byte(csv), 0644); err != nil {
		t.Fatal(err)
	}
	return bench.BIRD{DBRoot: dbRoot}, filepath.Join(root, "work")
}

func TestEmbedTextIsShort(t *testing.T) {
	ds, work := prepTestDB(t)
	emb := &countingEmbedder{}
	_, cleanup, err := prepareBirdStore(ds, "shop", work, emb, "e", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if emb.embeds != 30 {
		t.Fatalf("embedded %d tables", emb.embeds)
	}
	var wide, orders string
	for _, s := range emb.texts {
		if n := utf8.RuneCountInString(s); n > maxEmbedRunes {
			t.Errorf("embed text of %d runes:\n%.200s", n, s)
		}
		switch {
		case strings.Contains(s, "Table: wide"):
			wide = s
		case strings.Contains(s, "Table: orders"):
			orders = s
		}
	}
	if !strings.HasPrefix(wide, "Table wide with 200 columns\nTable: wide\nColumns: population_estimate_column_number_000, ") {
		t.Errorf("wide text:\n%s", wide)
	}
	if !strings.Contains(orders, "Columns: id, status\nColumn notes:\n- status: order status; state of the order") {
		t.Errorf("orders text:\n%s", orders)
	}
	if got := tableEmbedText(strings.Repeat("é", 2000), "t", nil, nil); utf8.RuneCountInString(got) != maxEmbedRunes {
		t.Errorf("long head: %d runes", utf8.RuneCountInString(got))
	}
}

// prepDescriber answers the folder LLM pass: a purpose for every table and
// one area holding every entry.
type prepDescriber struct{ calls int }

func (d *prepDescriber) Describe(_ context.Context, reqs []folder.Request) (map[string]folder.Response, error) {
	d.calls++
	out := map[string]folder.Response{}
	for _, r := range reqs {
		resp := folder.Response{Purposes: map[string]string{}}
		for _, tb := range r.Tables {
			resp.Purposes[tb.Name] = "Purpose of " + tb.Name + "."
		}
		if r.Kind == folder.KindGrouping {
			area := folder.ResponseArea{Name: "Shop Data", Summary: "Everything in the shop."}
			for _, e := range r.Entries {
				area.Tables = append(area.Tables, e.Name)
			}
			resp.Areas = []folder.ResponseArea{area}
		}
		out[r.ID] = resp
	}
	return out, nil
}

func TestPrepareOnlyMakesNoChatCalls(t *testing.T) {
	ds, work := prepTestDB(t)
	emb := &countingEmbedder{}
	var w bytes.Buffer
	p := &benchPrepare{ds: ds, dbIDs: []string{"shop"}, workDir: work, embedder: emb, embeddingModel: "e",
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), w: &w}
	if err := p.run(); err != nil {
		t.Fatal(err)
	}
	if emb.calls != 0 || emb.embeds != 30 {
		t.Fatalf("chat calls %d, embeds %d", emb.calls, emb.embeds)
	}
	if !strings.Contains(w.String(), "shop") || !strings.Contains(w.String(), " llm ") {
		t.Errorf("summary:\n%s", w.String())
	}
	metaPath := benchStorePath(work, "shop", filepath.Join(ds.DBRoot, "shop", "shop.sqlite"))
	readme, err := os.ReadFile(filepath.Join(birdFolderPath(metaPath), "README.md"))
	if err != nil || !strings.Contains(string(readme), "not grouped yet") {
		t.Errorf("folder README: %v\n%s", err, readme)
	}
}

func TestFolderLLMPassLedgerAndReembed(t *testing.T) {
	ds, work := prepTestDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	zero := func() float64 { return 0 }

	// Over budget: refused before any LLM call.
	d := &prepDescriber{}
	p := &benchPrepare{ds: ds, dbIDs: []string{"shop"}, workDir: work, embedder: &countingEmbedder{}, embeddingModel: "e", log: log, w: io.Discard,
		describer: d, model: "claude-haiku-5-5", batch: true, ledgerPath: ledger, runName: "test", sessionCost: zero,
		guard: budgetGuard{budget: 1, atStart: 0.99999, sessionUSD: zero}}
	if err := p.run(); err == nil || !strings.Contains(err.Error(), "budget") || d.calls != 0 {
		t.Fatalf("over budget: err %v, calls %d", err, d.calls)
	}

	emb := &countingEmbedder{}
	var w bytes.Buffer
	p.embedder, p.w, p.guard = emb, &w, budgetGuard{budget: 5, sessionUSD: zero}
	if err := p.run(); err != nil {
		t.Fatal(err)
	}
	if d.calls != 2 || emb.calls != 0 {
		t.Fatalf("describe calls %d (want purposes + grouping), chat calls %d", d.calls, emb.calls)
	}
	data, err := os.ReadFile(ledger)
	if err != nil || !strings.Contains(string(data), `"kind":"folder-llm"`) || !strings.Contains(string(data), "estimated cost") {
		t.Fatalf("ledger: %v\n%s", err, data)
	}
	if spent, _ := ledgerTotal(ledger); spent <= 0 {
		t.Errorf("ledger total %f", spent)
	}
	var withPurpose int
	for _, s := range emb.texts {
		if utf8.RuneCountInString(s) > maxEmbedRunes {
			t.Errorf("re-embed text too long")
		}
		if strings.HasPrefix(s, "Purpose of ") {
			withPurpose++
		}
	}
	if withPurpose != 30 || !strings.Contains(w.String(), "re-embedded 30 tables") {
		t.Errorf("re-embedded %d with purposes:\n%s", withPurpose, w.String())
	}
	metaPath := benchStorePath(work, "shop", filepath.Join(ds.DBRoot, "shop", "shop.sqlite"))
	readme, _ := os.ReadFile(filepath.Join(birdFolderPath(metaPath), "README.md"))
	if !strings.Contains(string(readme), "shop_data/ (30 tables): Shop Data") {
		t.Errorf("README:\n%s", readme)
	}

	// Nothing left to do: no call, no ledger line.
	before := len(data)
	if err := p.run(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(ledger)
	if d.calls != 2 || len(data) != before {
		t.Errorf("second run: calls %d, ledger grew %d bytes", d.calls, len(data)-before)
	}
}
