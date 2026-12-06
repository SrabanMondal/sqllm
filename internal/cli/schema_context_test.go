package cli

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
)

// ---------- fakes ----------

// memStore is an in-memory db.Store. Semantic search returns semOrder (by
// name) regardless of the query, so tests control the ranking.
type memStore struct {
	tables   []db.TableSchema
	semOrder []string
	semErr   error
	semCalls int
}

func (s *memStore) InitSchema() error                 { return nil }
func (s *memStore) SaveTables([]db.TableSchema) error { return nil }
func (s *memStore) DeleteTable(string) error          { return nil }
func (s *memStore) GetTables() ([]db.TableSchema, error) {
	return append([]db.TableSchema(nil), s.tables...), nil
}
func (s *memStore) GetTableByName(name string) (*db.TableSchema, error) {
	for i := range s.tables {
		if s.tables[i].TableName == name {
			t := s.tables[i]
			return &t, nil
		}
	}
	return nil, nil
}
func (s *memStore) GetTablesByFilter(bool, bool, bool, string) ([]db.TableSchema, error) {
	return nil, nil
}
func (s *memStore) FindRelevantTables(q string, k int, e llm.Client, m string) ([]db.TableSchema, error) {
	return s.FindRelevantTablesWithThreshold(q, k, 0.75, e, m)
}
func (s *memStore) FindRelevantTablesWithThreshold(_ string, k int, _ float32, _ llm.Client, _ string) ([]db.TableSchema, error) {
	s.semCalls++
	if s.semErr != nil {
		return nil, s.semErr
	}
	var out []db.TableSchema
	for _, n := range s.semOrder {
		if len(out) >= k {
			break
		}
		if t, _ := s.GetTableByName(n); t != nil {
			out = append(out, *t)
		}
	}
	return out, nil
}
func (s *memStore) SearchTablesByKeyword(string) ([]db.TableSchema, error) { return nil, nil }
func (s *memStore) UpdateIntent(string, string, string, float64) error     { return nil }
func (s *memStore) UpdateColumnHint(string, string, string) error          { return nil }
func (s *memStore) SaveEmbedding(string, []float32) error                  { return nil }

// recordingLLM answers with fixed SQL and keeps every prompt it was sent.
type recordingLLM struct {
	*fakeLLM
	prompts []string
}

func newRecordingLLM(reply string) *recordingLLM {
	return &recordingLLM{fakeLLM: &fakeLLM{reply: reply}}
}

func (r *recordingLLM) Generate(model, prompt string, tools ...llm.ToolDefinition) (*llm.LLMResponse, error) {
	r.prompts = append(r.prompts, prompt)
	return r.fakeLLM.Generate(model, prompt, tools...)
}

func (r *recordingLLM) GenerateWithRetry(model, prompt string, tools ...llm.ToolDefinition) (*llm.LLMResponse, error) {
	return r.Generate(model, prompt, tools...)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// ---------- profile rendering ----------

func TestRenderColumnProfileShapes(t *testing.T) {
	long := strings.Repeat("x", 100)
	cases := []struct {
		name string
		col  db.ColumnData
		want string
	}{
		{
			name: "few values with shares",
			col: db.ColumnData{Name: "SEX", Type: "TEXT", SemanticHint: "gender", Profile: &db.ColumnProfile{
				Privacy: db.PrivacySamples, SampledRows: 100, TableRows: 100, DistinctCount: 3, EmptyFraction: 0.07,
				TopValues: []db.ValueCount{{Value: "F", Count: 52}, {Value: "M", Count: 41}, {Value: "", Count: 7}},
			}},
			want: "  - SEX (TEXT) // gender; 3 distinct: 'F' 52%, 'M' 41%, '' 7%",
		},
		{
			name: "numeric range",
			col: db.ColumnData{Name: "year", Type: "INTEGER", Profile: &db.ColumnProfile{
				Privacy: db.PrivacyShape, SampledRows: 1000, TableRows: 5000, DistinctCount: 68, NullFraction: 0.02,
				Min: "1950", Max: "2017",
			}},
			want: "  - year (INTEGER) // range 1950..2017, 2% null",
		},
		{
			name: "many distinct values",
			col: db.ColumnData{Name: "keywords", Type: "TEXT", Profile: &db.ColumnProfile{
				Privacy: db.PrivacySamples, SampledRows: 5000, TableRows: 50000, DistinctCount: 1000, DistinctCapped: true,
				TopValues: []db.ValueCount{{Value: "Flying", Count: 400}, {Value: "Flying,Trample", Count: 100}},
			}},
			want: "  - keywords (TEXT) // 1000+ distinct; e.g. 'Flying', 'Flying,Trample'",
		},
		{
			name: "masked",
			col: db.ColumnData{Name: "email", Type: "TEXT", Profile: &db.ColumnProfile{
				Privacy: db.PrivacySamples, SampledRows: 100, TableRows: 100, DistinctCount: 100, Masked: true,
			}},
			want: "  - email (TEXT) // personal data, values hidden",
		},
		{
			name: "no profile renders as before",
			col:  db.ColumnData{Name: "id", Type: "INTEGER", SemanticHint: "row id", PrimaryKey: true},
			want: "  - id (INTEGER) // row id PK",
		},
		{
			name: "schema privacy renders as before",
			col: db.ColumnData{Name: "id", Type: "INTEGER", Profile: &db.ColumnProfile{
				Privacy: db.PrivacySchema, SampledRows: 10, DistinctCount: 10,
			}},
			want: "  - id (INTEGER)",
		},
		{
			name: "numbers unquoted, NULL share listed, keys before comment",
			col: db.ColumnData{Name: "flag", Type: "INTEGER", IsForeignKey: true, RefTable: "f", RefColumn: "id", Profile: &db.ColumnProfile{
				Privacy: db.PrivacySamples, SampledRows: 200, TableRows: 200, DistinctCount: 2, NullFraction: 0.1,
				TopValues: []db.ValueCount{{Value: "0", Count: 150}, {Value: "1", Count: 30}},
			}},
			want: "  - flag (INTEGER) FK→f.id // 2 distinct: 0 75%, 1 15%, NULL 10%",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := renderColumnLine(c.col, tableRenderOptions{Profiles: true})
			if got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}

	t.Run("long values truncated", func(t *testing.T) {
		col := db.ColumnData{Name: "notes", Type: "TEXT", Profile: &db.ColumnProfile{
			Privacy: db.PrivacySamples, SampledRows: 10, TableRows: 10, DistinctCount: 5,
			TopValues: []db.ValueCount{{Value: long, Count: 2}, {Value: long + "a", Count: 2}, {Value: long + "b", Count: 2},
				{Value: long + "c", Count: 2}, {Value: long + "d", Count: 2}},
		}}
		got := renderColumnProfile(col)
		if strings.Contains(got, strings.Repeat("x", 31)) {
			t.Errorf("a value longer than %d runes was not clipped: %q", maxValueRunes, got)
		}
		if !strings.Contains(got, "…") {
			t.Errorf("clipped value should end in …: %q", got)
		}
		if n := utf8.RuneCountInString(got); n > maxProfileRunes {
			t.Errorf("profile is %d runes, cap is %d: %q", n, maxProfileRunes, got)
		}
	})
}

func TestRenderTableContextProfilesToggle(t *testing.T) {
	tbl := db.TableSchema{TableName: "people", Intent: "one row per person",
		Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", PrimaryKey: true, Profile: &db.ColumnProfile{Privacy: db.PrivacySamples, SampledRows: 10, TableRows: 12345, DistinctCount: 10, Min: "1", Max: "10"}},
			{Name: "city_id", Type: "INTEGER", IsForeignKey: true, RefTable: "city", RefColumn: "id"},
		},
		ForeignKeys: []db.ForeignKey{{FromTable: "people", FromColumn: "city_id", ToTable: "city", ToColumn: "id"}},
	}
	store := &memStore{tables: []db.TableSchema{tbl, {TableName: "city", Intent: "cities"}}}

	// A profile made under a looser mode is cut down to the run's mode.
	email := db.ColumnData{Name: "contact_email", Type: "TEXT", Profile: &db.ColumnProfile{
		Privacy: db.PrivacySamplesUnmasked, SampledRows: 4, DistinctCount: 2,
		TopValues: []db.ValueCount{{Value: "a@b.com", Count: 2}}, Min: "a@b.com", Max: "z@b.com"}}
	if got := renderColumnLine(email, tableRenderOptions{Profiles: true, Privacy: db.PrivacySamples}); strings.Contains(got, "@") {
		t.Errorf("samples mode leaked a value from an unmasked profile: %s", got)
	}
	if got := renderColumnLine(email, tableRenderOptions{Profiles: true, Privacy: db.PrivacyShape}); strings.Contains(got, "@") {
		t.Errorf("shape mode leaked a value: %s", got)
	}
	if got := renderColumnLine(email, tableRenderOptions{Profiles: true, Privacy: db.PrivacySamplesUnmasked}); !strings.Contains(got, "a@b.com") {
		t.Errorf("samples-unmasked should keep values: %s", got)
	}

	off := renderTableContext(tbl, intentsFromTables(store.tables), tableRenderOptions{})
	if legacy := buildFullTableContext(tbl, store); off != legacy {
		t.Fatalf("profiles off must match the legacy renderer\n off: %q\nlegacy: %q", off, legacy)
	}
	if strings.Contains(off, "rows") || strings.Contains(off, "range") {
		t.Errorf("profiles off leaked profile text: %q", off)
	}
	on := renderTableContext(tbl, intentsFromTables(store.tables), tableRenderOptions{Profiles: true})
	for _, want := range []string{"-- Table: people (12,345 rows)\n", "  - id (INTEGER) PK // range 1..10\n", "(Intent: cities)"} {
		if !strings.Contains(on, want) {
			t.Errorf("profiles on: missing %q in\n%s", want, on)
		}
	}
}

// ---------- token estimate ----------

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0}, {"a", 1}, {"abc", 1}, {"abcd", 2}, {strings.Repeat("x", 300), 100}, {"ééé", 1},
	}
	for _, c := range cases {
		if got := estimateTokens(c.in); got != c.want {
			t.Errorf("estimateTokens(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	// Conservative: never below chars/4 (the prose average).
	s := "  - customer_id (INTEGER) FK→customers.customer_id // who placed it"
	if estimateTokens(s) < len(s)/4 {
		t.Errorf("estimate below chars/4")
	}
}

// ---------- full_schema ----------

func TestFullSchemaRendersProfilesOnlyWhenOn(t *testing.T) {
	store := &memStore{tables: []db.TableSchema{{TableName: "t", Columns: []db.ColumnData{
		{Name: "sex", Type: "TEXT", Profile: &db.ColumnProfile{Privacy: db.PrivacySamples, SampledRows: 10, TableRows: 10, DistinctCount: 2,
			TopValues: []db.ValueCount{{Value: "F", Count: 6}, {Value: "M", Count: 4}}}},
	}}}}

	for _, on := range []bool{false, true} {
		client := newRecordingLLM("SELECT 1")
		gen, err := fullSchemaStrategy{}.Generate(AskPipelineInput{Query: "q", Store: store, AskClient: client, RenderProfiles: on}, "m", quietLog())
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(client.prompts[0], "2 distinct: 'F' 60%, 'M' 40%")
		if has != on {
			t.Errorf("RenderProfiles=%t: profile in prompt = %t\n%s", on, has, client.prompts[0])
		}
		if gen.ContextTokens <= 0 {
			t.Errorf("RenderProfiles=%t: ContextTokens = %d", on, gen.ContextTokens)
		}
	}
}

// ---------- routed ----------

func TestRoutedSendsWholeSchemaWhenItFits(t *testing.T) {
	store := &memStore{tables: []db.TableSchema{
		{TableName: "a", Columns: []db.ColumnData{{Name: "id", Type: "INTEGER"}}},
		{TableName: "B", Columns: []db.ColumnData{{Name: "id", Type: "INTEGER"}}},
		{TableName: "c", Columns: []db.ColumnData{{Name: "id", Type: "INTEGER"}}},
	}}
	client := newRecordingLLM("SELECT 1")
	gen, err := routedStrategy{}.Generate(AskPipelineInput{
		Query: "how many a?", Store: store, AskClient: client, Runtime: &runtimecfg.Runtime{},
	}, "m", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(gen.RetrievedTables, ","); got != "a,b,c" {
		t.Errorf("RetrievedTables = %s", got)
	}
	p := client.prompts[0]
	if !strings.HasPrefix(p, "how many a?\n\nDatabase schema (all tables):\n") || strings.Contains(p, "Showing") {
		t.Errorf("unexpected prompt:\n%s", p)
	}
	if store.semCalls != 0 {
		t.Errorf("semantic search ran %d times although the schema fits", store.semCalls)
	}
	if gen.ContextTokens <= 0 || gen.ContextTokens > DefaultContextBudget {
		t.Errorf("ContextTokens = %d", gen.ContextTokens)
	}
}

// bigSchema makes n tables t00..t(n-1), each with 12 hinted columns.
func bigSchema(n int) []db.TableSchema {
	tables := make([]db.TableSchema, n)
	for i := range tables {
		name := fmt.Sprintf("t%02d", i)
		var cols []db.ColumnData
		for c := 0; c < 12; c++ {
			cols = append(cols, db.ColumnData{Name: fmt.Sprintf("%s_col%02d", name, c), Type: "TEXT",
				SemanticHint: "a column hint that takes up some room in the prompt"})
		}
		tables[i] = db.TableSchema{TableName: name, Intent: "filler table number " + name, Columns: cols}
	}
	return tables
}

func TestRoutedSelectsTopTablesInFullWithinBudget(t *testing.T) {
	tables := bigSchema(30)
	// t05 references t28, which semantic search ranks last.
	tables[5].Columns[0].IsForeignKey = true
	tables[5].Columns[0].RefTable, tables[5].Columns[0].RefColumn = "t28", "t28_col00"
	tables[5].ForeignKeys = []db.ForeignKey{{FromTable: "t05", FromColumn: "t05_col00", ToTable: "t28", ToColumn: "t28_col00"}}

	sem := []string{"t05", "t17", "t03"}
	for _, tb := range tables {
		if tb.TableName != "t05" && tb.TableName != "t17" && tb.TableName != "t03" && tb.TableName != "t28" {
			sem = append(sem, tb.TableName)
		}
	}
	sem = append(sem, "t28")
	store := &memStore{tables: tables, semOrder: sem}

	one := estimateTokens(renderTableContext(tables[0], nil, tableRenderOptions{}) + "\n")
	budget := one*4 + one/2 // room for 4 tables, not 5
	client := newRecordingLLM("SELECT 1")
	gen, err := routedStrategy{}.Generate(AskPipelineInput{
		Query: "zzz qqq", Store: store, AskClient: client, Runtime: &runtimecfg.Runtime{}, ContextBudget: budget,
	}, "m", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	p := client.prompts[0]

	if gen.ContextTokens > budget {
		t.Errorf("context %d tokens over budget %d", gen.ContextTokens, budget)
	}
	if got := strings.Join(gen.RetrievedTables, ","); got != "t03,t05,t17,t28" {
		t.Errorf("RetrievedTables = %s, want t03,t05,t17,t28", got)
	}
	if !strings.Contains(p, "Showing 4 of 30 tables most relevant to the question.\n") {
		t.Errorf("note line missing:\n%s", p[:200])
	}
	// The FK neighbour comes right after the table that references it.
	if i, j := strings.Index(p, "-- Table: t05\n"), strings.Index(p, "-- Table: t28\n"); i < 0 || j < i || strings.Index(p, "-- Table: t17\n") < j {
		t.Errorf("order wrong: t05@%d t28@%d", i, j)
	}
	// Every sent table is complete; no other table appears at all.
	sent := map[string]bool{}
	for _, n := range gen.RetrievedTables {
		sent[n] = true
	}
	for _, tb := range tables {
		in := strings.Contains(p, "-- Table: "+tb.TableName+"\n")
		if in != sent[tb.TableName] {
			t.Errorf("%s in prompt = %t, in RetrievedTables = %t", tb.TableName, in, sent[tb.TableName])
		}
		for _, c := range tb.Columns {
			if strings.Contains(p, "  - "+c.Name+" ") != in {
				t.Errorf("table %s partially sent (column %s)", tb.TableName, c.Name)
			}
		}
	}
}

func TestRoutedLexicalRankingWithoutEmbeddings(t *testing.T) {
	mk := func(name string, cols ...string) db.TableSchema {
		t := db.TableSchema{TableName: name}
		for _, c := range cols {
			t.Columns = append(t.Columns, db.ColumnData{Name: c, Type: "TEXT", SemanticHint: strings.Repeat("padding ", 20)})
		}
		return t
	}
	tables := []db.TableSchema{
		mk("account", "account_id", "frequency"),
		mk("card", "card_id", "type"),
		mk("client", "client_id", "gender", "district_id"),
		mk("district", "district_id", "A2", "A3"),
		mk("loan", "loan_id", "amount"),
		mk("trans", "trans_id", "balance"),
	}
	store := &memStore{tables: tables, semErr: fmt.Errorf("no embeddings")}
	order := rankTablesForQuestion(AskPipelineInput{Query: "How many female clients are in each district?", Store: store,
		AskClient: newRecordingLLM(""), Runtime: &runtimecfg.Runtime{}}, tables, quietLog())
	first := []string{tables[order[0]].TableName, tables[order[1]].TableName}
	if !(first[0] == "client" && first[1] == "district") {
		t.Errorf("top two = %v, want [client district]", first)
	}
}

func TestSplitWordsAndStem(t *testing.T) {
	got := strings.Join(splitWords("clientID_district2Name categories"), " ")
	if got != "client id district 2 name categories" {
		t.Errorf("splitWords = %q", got)
	}
	for in, want := range map[string]string{"clients": "client", "categories": "category", "status": "status", "class": "class", "id": "id"} {
		if got := stem(in); got != want {
			t.Errorf("stem(%q) = %q, want %q", in, got, want)
		}
	}
}
