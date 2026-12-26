package cli

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
)

func TestCleanSQL(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "SELECT 1", "SELECT 1"},
		{"whitespace", "  \n SELECT 1 \n\t", "SELECT 1"},
		{"sql fence", "```sql\nSELECT a FROM t\n```", "SELECT a FROM t"},
		{"upper tag", "```SQL\nSELECT 1\n```", "SELECT 1"},
		{"sqlite tag", "```sqlite\nSELECT 1;\n```", "SELECT 1;"},
		{"no tag", "```\nSELECT 1\n```", "SELECT 1"},
		{"fence with outer space", "\n  ```sql\nSELECT 1\n```  \n", "SELECT 1"},
		{"crlf", "```sql\r\nSELECT 1\r\n```", "SELECT 1"},
		{"one line", "```SELECT 1```", "SELECT 1"},
		{"one line tag", "```sql SELECT 1```", "SELECT 1"},
		{"no closing fence", "```sql\nSELECT 1", "SELECT 1"},
		{"only closing fence", "SELECT 1\n```", "SELECT 1"},
		{"first line is sql, not a tag", "```SELECT\n  a FROM t\n```", "SELECT\n  a FROM t"},
		{"multi-line body kept", "```sql\nSELECT a,\n  b\nFROM t\nWHERE x = '```'\n```", "SELECT a,\n  b\nFROM t\nWHERE x = '```'"},
		{"backticks inside kept", "SELECT `name` FROM t", "SELECT `name` FROM t"},
		{"only fences", "```sql\n```", ""},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cleanSQL(c.in); got != c.want {
				t.Errorf("cleanSQL(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestParseAskPipelineMode(t *testing.T) {
	cases := []struct {
		in   string
		want AskPipelineMode
	}{
		{"legacy_agent", AskModeLegacyAgent},
		{"legacy_single_shot", AskModeLegacySingleShot},
		{"legacy_no_agent", AskModeLegacyNoAgent},
		{"full_schema", AskModeFullSchema},
		{" full_schema ", AskModeFullSchema},
		// deprecated aliases
		{"full_agent", AskModeLegacyAgent},
		{"single_shot", AskModeLegacySingleShot},
		{"no_agent", AskModeLegacyNoAgent},
	}
	for _, c := range cases {
		got, err := ParseAskPipelineMode(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseAskPipelineMode(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "agents", "FULL_AGENT"} {
		if _, err := ParseAskPipelineMode(bad); err == nil {
			t.Errorf("ParseAskPipelineMode(%q) should fail", bad)
		}
	}
}

func TestStrategyRegistryMatchesNames(t *testing.T) {
	for name, s := range strategies {
		if s.Name() != name {
			t.Errorf("registry key %q holds strategy named %q", name, s.Name())
		}
	}
	if got := strings.Join(AskModeNames(), ","); got != "agent,full_schema,legacy_agent,legacy_no_agent,legacy_single_shot,routed" {
		t.Errorf("AskModeNames() = %s", got)
	}
	s, err := lookupStrategy("")
	if err != nil || s.Name() != DefaultAskMode {
		t.Fatalf("empty mode should resolve to %s, got %v, %v", DefaultAskMode, s, err)
	}
}

// A result written under an old mode name counts as done for the new name.
func TestBirdResumeKeyNormalizesOldModeNames(t *testing.T) {
	old := birdCaseResult{Mode: "full_agent", QuestionID: 7, Evidence: true, Model: "m"}
	cur := birdCaseResult{Mode: string(AskModeLegacyAgent), QuestionID: 7, Evidence: true, Model: "m"}
	if old.key() != cur.key() {
		t.Fatalf("keys differ: %q vs %q", old.key(), cur.key())
	}

	path := filepath.Join(t.TempDir(), "results.jsonl")
	line := `{"question_id":7,"mode":"full_agent","evidence":true,"model":"m","status":"correct"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0644); err != nil {
		t.Fatal(err)
	}
	rs, err := readBirdResults(path)
	if err != nil || len(rs) != 1 {
		t.Fatalf("readBirdResults: %v, %d results", err, len(rs))
	}
	if rs[0].Mode != string(AskModeLegacyAgent) {
		t.Fatalf("mode read as %q, want %q", rs[0].Mode, AskModeLegacyAgent)
	}
	opts := birdEvalOptions{Modes: []AskPipelineMode{AskModeLegacyAgent}, Evidence: true}
	if got := filterBirdResults(rs, []bench.Question{{ID: "7"}}, opts, "m"); len(got) != 1 {
		t.Fatalf("old result should be kept by the summary filter, got %d", len(got))
	}
}

func TestReadOnlySQLiteDSN(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/data/x.db", "file:/data/x.db?mode=ro"},
		{`C:\data\x.db`, "file:C:/data/x.db?mode=ro"},
		{"data/a?b#c%d.db", "file:data/a%3Fb%23c%25d.db?mode=ro"},
		{"file:/data/x.db", "file:/data/x.db?mode=ro"},
		{"file:/data/x.db?mode=ro", "file:/data/x.db?mode=ro"},
		{"file:/data/x.db?mode=rwc&cache=shared", "file:/data/x.db?cache=shared&mode=ro"},
		{"FILE:C:/data/x.db", "file:C:/data/x.db?mode=ro"},
	}
	for _, c := range cases {
		got, err := readOnlySQLiteDSN(c.in)
		if filepath.Separator == '/' && strings.Contains(c.in, `\`) {
			continue // backslash paths only convert on Windows
		}
		if err != nil || got != c.want {
			t.Errorf("readOnlySQLiteDSN(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestReadOnlyPostgresDSN(t *testing.T) {
	got, err := readOnlyPostgresDSN("postgres://u:p@localhost:5432/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "sslmode=disable") {
		t.Fatalf("got %q", got)
	}
	if o := postgresOptions(t, got); o != "-c default_transaction_read_only=on" {
		t.Fatalf("options = %q", o)
	}

	// Options already in the URL stay and ours come last; a contrary parameter goes.
	got, err = readOnlyPostgresDSN("postgres://u:p@h/db?options=-c%20search_path%3Dx&default_transaction_read_only=off")
	if err != nil {
		t.Fatal(err)
	}
	if o := postgresOptions(t, got); o != "-c search_path=x -c default_transaction_read_only=on" {
		t.Fatalf("options = %q", o)
	}
	if strings.Contains(got, "=off") {
		t.Fatalf("got %q", got)
	}
}

// Even if a write statement got past isSafeQuery, the pipeline's connection
// to a SQLite target refuses it.
func TestPipelineTargetConnectionIsReadOnly(t *testing.T) {
	path := newTargetDB(t)

	target, err := openReadOnlyTarget("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()

	for _, stmt := range []string{
		"DELETE FROM t",
		"INSERT INTO t VALUES (3, 'z')",
		"UPDATE t SET name = 'w'",
		"DROP TABLE t",
		"CREATE TABLE u (a INTEGER)",
	} {
		if _, err := executeQuery(target, stmt); err == nil {
			t.Errorf("%q ran on the read-only connection", stmt)
		}
		if _, err := target.Exec(stmt); err == nil {
			t.Errorf("Exec(%q) ran on the read-only connection", stmt)
		}
	}
	res, err := executeQuery(target, "SELECT id FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %d, want 2 (table must be unchanged)", len(res.Rows))
	}
}

// End to end with a fake model: a fenced answer is cleaned, run on the
// target, and an old mode name still works.
func TestRunAskPipelineStripsFencesAndRuns(t *testing.T) {
	path := newTargetDB(t)
	store := newTestStore(t)

	for _, mode := range []AskPipelineMode{"no_agent", AskModeLegacyNoAgent, AskModeFullSchema} {
		client := &fakeLLM{reply: "```sql\nSELECT name FROM t ORDER BY id\n```"}
		res, err := RunAskPipeline(AskPipelineInput{
			Query:           "names",
			Runtime:         &runtimecfg.Runtime{DatabaseURL: path},
			Store:           store,
			AskClient:       client,
			EnableExecution: true,
			Mode:            mode,
		})
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if res.FinalSQL != "SELECT name FROM t ORDER BY id" {
			t.Errorf("%s: FinalSQL = %q", mode, res.FinalSQL)
		}
		if res.ExecutionErr != nil || res.ExecutionResult == nil || len(res.ExecutionResult.Rows) != 2 {
			t.Errorf("%s: execution = %+v, %v", mode, res.ExecutionResult, res.ExecutionErr)
		}
		if client.calls != 1 {
			t.Errorf("%s: %d LLM calls, want 1 (no repair for a fenced but valid query)", mode, client.calls)
		}
	}
}

func newTargetDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "target.db")
	w, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, s := range []string{
		"CREATE TABLE t (id INTEGER, name TEXT)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'y')",
	} {
		if _, err := w.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func newTestStore(t *testing.T) db.Store {
	t.Helper()
	sdb, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	store := db.NewSQLiteStore(sdb, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := store.InitSchema(); err != nil {
		t.Fatal(err)
	}
	return store
}

type fakeLLM struct {
	reply string
	calls int
}

func (f *fakeLLM) Generate(_ string, _ string, _ ...llm.ToolDefinition) (*llm.LLMResponse, error) {
	f.calls++
	return &llm.LLMResponse{Content: f.reply}, nil
}

func (f *fakeLLM) GenerateWithRetry(model string, prompt string, tools ...llm.ToolDefinition) (*llm.LLMResponse, error) {
	return f.Generate(model, prompt, tools...)
}

func (f *fakeLLM) Embed(string, string) ([]float32, error) { return []float32{1}, nil }

func (f *fakeLLM) GenerateIntent(string, string) (string, float64, error) { return "", 0, nil }

func (f *fakeLLM) Converse(context.Context, llm.ConverseRequest) (*llm.ConverseResponse, error) {
	f.calls++
	return &llm.ConverseResponse{Content: []llm.ContentBlock{llm.TextBlock(f.reply)}, StopReason: llm.StopEndTurn}, nil
}
