package cli

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/bench"
)

func TestProviderErrorsAreNotScoredAsWrong(t *testing.T) {
	if !isProviderError(errors.New("ask reasoning failed at iteration 1: LLM request failed after 4 retries: LLM API request failed: HTTP 429: rate")) {
		t.Fatal("rate-limit failure should be classed as a provider error")
	}
	if isProviderError(errors.New("LLM failed to produce SQL within 5 iterations")) {
		t.Fatal("model failing to answer is a wrong answer, not a provider error")
	}
}

func TestBirdPromptEvidence(t *testing.T) {
	q := bench.Question{Text: "How many?", Evidence: "rate = a / b"}
	if got := birdPrompt(q, false); got != "How many?" {
		t.Fatalf("without evidence got %q", got)
	}
	if got := birdPrompt(q, true); got == "How many?" {
		t.Fatal("evidence should be appended when on")
	}
}

// prepareBirdStore reads schema from the dataset, hints from its Describer
// (DescRoot, not DBRoot), caches under the old file name and reuses it.
func TestPrepareBirdStoreUsesDatasetDescriber(t *testing.T) {
	root := t.TempDir()
	dbRoot := filepath.Join(root, "padded")
	descRoot := filepath.Join(root, "orig")
	if err := os.MkdirAll(filepath.Join(dbRoot, "shop"), 0755); err != nil {
		t.Fatal(err)
	}
	w, err := sql.Open("sqlite3", filepath.Join(dbRoot, "shop", "shop.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec("CREATE TABLE orders (id INTEGER, status TEXT)"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	descDir := filepath.Join(descRoot, "shop", "database_description")
	if err := os.MkdirAll(descDir, 0755); err != nil {
		t.Fatal(err)
	}
	csv := "\xEF\xBB\xBForiginal_column_name,column_name,column_description,data_format,value_description\nstatus,order status,state of the order,text,paid or open\n"
	if err := os.WriteFile(filepath.Join(descDir, "orders.csv"), []byte(csv), 0644); err != nil {
		t.Fatal(err)
	}

	ds := bench.BIRD{DBRoot: dbRoot, DescRoot: descRoot}
	work := filepath.Join(root, "work")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	emb := &countingEmbedder{}
	store, cleanup, err := prepareBirdStore(ds, "shop", work, emb, "e", log)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := store.GetTables()
	cleanup()
	if err != nil || len(tables) != 1 {
		t.Fatalf("tables: %v, %v", tables, err)
	}
	var hint string
	for _, c := range tables[0].Columns {
		if c.Name == "status" {
			hint = c.SemanticHint
		}
	}
	if hint != "order status; state of the order; values: paid or open" {
		t.Errorf("status hint = %q", hint)
	}
	if !strings.Contains(tables[0].Intent, "state of the order") {
		t.Errorf("intent = %q", tables[0].Intent)
	}
	if _, err := os.Stat(benchStorePath(work, "shop", filepath.Join(dbRoot, "shop", "shop.sqlite"))); err != nil {
		t.Errorf("cache file not at the expected name: %v", err)
	}

	if emb.embeds != 1 {
		t.Errorf("first prepare embedded %d tables, want 1", emb.embeds)
	}

	emb2 := &countingEmbedder{}
	_, cleanup2, err := prepareBirdStore(ds, "shop", work, emb2, "e", log)
	if err != nil {
		t.Fatal(err)
	}
	cleanup2()
	if emb2.embeds != 0 {
		t.Errorf("second prepare should reuse the cache, made %d embed calls", emb2.embeds)
	}
}

type countingEmbedder struct {
	fakeLLM
	embeds int
}

func (c *countingEmbedder) Embed(string, string) ([]float32, error) {
	c.embeds++
	return []float32{1}, nil
}

// The cache file name must stay what it was when prepareBirdStore took the
// raw --db-root: <dbID>-<first 4 bytes of sha256(lower(abs(dbRoot)))>.meta.db.
func TestBenchStorePathKeepsOldCacheName(t *testing.T) {
	for _, dbRoot := range []string{
		`G:\dev\sqllm-data\bird\dev_databases`,
		"data/bird/dev_databases/",
		".",
	} {
		ds := bench.BIRD{DBRoot: dbRoot}
		sqlitePath := filepath.Join(ds.DBRoot, "toxicology", "toxicology.sqlite")
		got := benchStorePath("work", "toxicology", sqlitePath)

		// the formula prepareBirdStore used before it took a bench.Dataset
		absRoot, _ := filepath.Abs(dbRoot)
		sum := sha256.Sum256([]byte(strings.ToLower(absRoot)))
		want := filepath.Join("work", fmt.Sprintf("%s-%x.meta.db", "toxicology", sum[:4]))
		if got != want {
			t.Errorf("dbRoot %q: got %s, want %s", dbRoot, got, want)
		}
	}
}
