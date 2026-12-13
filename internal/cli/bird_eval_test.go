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
	"github.com/SrabanMondal/text2sql/internal/db"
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
	store, cleanup, err := prepareBirdStore(ds, "shop", work, emb, "e", "", log)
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
	_, cleanup2, err := prepareBirdStore(ds, "shop", work, emb2, "e", "", log)
	if err != nil {
		t.Fatal(err)
	}
	cleanup2()
	if emb2.embeds != 0 {
		t.Errorf("second prepare should reuse the cache, made %d embed calls", emb2.embeds)
	}
}

// A cached store made before profiles existed gets profiles without a single
// embed call, under the same file name; a new privacy mode re-profiles it.
func TestPrepareBirdStoreAddsProfilesWithoutEmbedding(t *testing.T) {
	root := t.TempDir()
	dbRoot := filepath.Join(root, "bird")
	if err := os.MkdirAll(filepath.Join(dbRoot, "shop"), 0755); err != nil {
		t.Fatal(err)
	}
	sqlitePath := filepath.Join(dbRoot, "shop", "shop.sqlite")
	w, err := sql.Open("sqlite3", sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"CREATE TABLE orders (id INTEGER, status TEXT, email TEXT)",
		"INSERT INTO orders VALUES (1, 'paid', 'a@x.com'), (2, 'open', 'b@x.com'), (3, 'paid', 'c@x.com')",
	} {
		if _, err := w.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()

	ds := bench.BIRD{DBRoot: dbRoot}
	work := filepath.Join(root, "work")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, cleanup, err := prepareBirdStore(ds, "shop", work, &countingEmbedder{}, "e", "", log); err != nil {
		t.Fatal(err)
	} else {
		cleanup()
	}

	// Turn the cache into an old one: no profiles, no recorded mode.
	metaPath := benchStorePath(work, "shop", sqlitePath)
	m, err := sql.Open("sqlite3", metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec("UPDATE columns SET profile = NULL; UPDATE tables SET profile_privacy = NULL"); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()

	statusOf := func(privacy string) (*db.ColumnProfile, *db.ColumnProfile, int) {
		t.Helper()
		emb := &countingEmbedder{}
		store, cleanup, err := prepareBirdStore(ds, "shop", work, emb, "e", privacy, log)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		tbl, err := store.GetTableByName("orders")
		if err != nil || tbl == nil {
			t.Fatalf("orders: %v", err)
		}
		if len(tbl.Embedding) == 0 {
			t.Fatal("embedding lost")
		}
		var status, email *db.ColumnProfile
		for _, c := range tbl.Columns {
			switch c.Name {
			case "status":
				status = c.Profile
			case "email":
				email = c.Profile
			}
		}
		return status, email, emb.embeds
	}

	status, email, embeds := statusOf("samples")
	if embeds != 0 {
		t.Errorf("adding profiles made %d embed calls", embeds)
	}
	if status == nil || status.Privacy != db.PrivacySamples || len(status.TopValues) == 0 || status.TopValues[0].Value != "paid" {
		t.Fatalf("status profile = %+v", status)
	}
	if email == nil || !email.Masked || len(email.TopValues) != 0 {
		t.Errorf("email profile = %+v", email)
	}

	status, _, embeds = statusOf("shape")
	if embeds != 0 || status == nil || status.Privacy != db.PrivacyShape || len(status.TopValues) != 0 {
		t.Errorf("shape: embeds %d profile %+v", embeds, status)
	}
	status, _, embeds = statusOf("schema")
	if embeds != 0 || status != nil {
		t.Errorf("schema: embeds %d profile %+v", embeds, status)
	}
	if entries, _ := os.ReadDir(work); len(entries) != 1 {
		t.Errorf("work dir should hold the one cache file, has %d entries", len(entries))
	}
}

type countingEmbedder struct {
	fakeLLM
	embeds int
	texts  []string
}

func (c *countingEmbedder) Embed(_ string, text string) ([]float32, error) {
	c.embeds++
	c.texts = append(c.texts, text)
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
