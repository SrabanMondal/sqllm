package folder

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
)

func TestStoredDescriptionPlaceholder(t *testing.T) {
	cols := []db.ColumnData{col("a", "TEXT"), col("b", "TEXT")}
	for intent, want := range map[string]string{
		"":                                    "",
		"Table t with 2 columns":              "",
		"Table t with 2 columns, covering: a": "",
		"Table  t with 2 columns, covering: a; b and more": "",
		"Table t with 20 columns":                          "Table t with 20 columns",
		"Orders placed by customers.":                      "Orders placed by customers.",
	} {
		if got := storedDescription(db.TableSchema{TableName: "t", Intent: intent, Columns: cols}); got != want {
			t.Errorf("storedDescription(%q) = %q, want %q", intent, got, want)
		}
	}
}

// noFKTables is a schema with no foreign keys: three families and loose
// tables, the shape of a Spider 2.0-Snow database.
func noFKTables() []db.TableSchema {
	var out []db.TableSchema
	sess := []db.ColumnData{col("visitId", "INTEGER"), col("date", "TEXT"), col("totals", "TEXT")}
	for _, d := range []string{"20160801", "20160802", "20160803", "20160804", "20160805"} {
		out = append(out, db.TableSchema{TableName: "GA.ga_sessions_" + d, Columns: sess})
	}
	acs := []db.ColumnData{col("geo_id", "TEXT"), col("total_pop", "REAL")}
	for _, y := range []string{"2015", "2016", "2017"} {
		out = append(out, db.TableSchema{TableName: "CENSUS.county_" + y + "_5yr", Columns: acs}) // year in the middle: a family
		out = append(out, db.TableSchema{TableName: "CENSUS.state" + y, Columns: acs})
	}
	for i := 0; i < 19; i++ {
		out = append(out, db.TableSchema{TableName: fmt.Sprintf("MISC.table_%c", 'a'+i), Columns: []db.ColumnData{col("id", "INTEGER"), col(fmt.Sprintf("v%d", i), "TEXT")}})
	}
	return out
}

func TestAutoAreasMode(t *testing.T) {
	fs := NewMemFS()
	res := compile(t, fixture(), fs, Options{})
	if res.AreasMode != AreasFK || !strings.Contains(file(t, fs, ManifestPath), `"areas_mode": "fk"`) {
		t.Fatalf("fixture: mode %q", res.AreasMode)
	}
	if strings.Contains(file(t, fs, "README.md"), "not grouped") {
		t.Error("fk README mentions grouping")
	}

	fs = NewMemFS()
	res = compile(t, noFKTables(), fs, Options{})
	if res.AreasMode != AreasLLM || res.Grouped || res.Tables != 30 || res.Families != 3 {
		t.Fatalf("no-FK schema: %+v", res)
	}
	readme := file(t, fs, "README.md")
	if !strings.Contains(readme, "areas are not grouped yet") || !strings.Contains(file(t, fs, ManifestPath), `"areas_mode": "llm"`) {
		t.Errorf("fallback README:\n%s", readme)
	}
	// Fallback areas are the foreign-key areas (one per table here).
	if res.Areas != 30 || !fs.Exists("ga_ga_sessions_20160801/ga_ga_sessions_20160801.md") {
		t.Errorf("fallback layout: %d areas, %v", res.Areas, fs.Paths()[:5])
	}
	if p := file(t, fs, "ga_ga_sessions_20160803/ga_ga_sessions_20160803.md"); !strings.Contains(p, "Family: one of 5 tables GA.ga_sessions_<YYYYMMDD> with the same columns") ||
		strings.Contains(p, "Similar tables") {
		t.Errorf("family member page:\n%s", p)
	}

	// --areas fk forces foreign-key areas.
	fs = NewMemFS()
	res = compile(t, noFKTables(), fs, Options{Areas: "fk"})
	if res.AreasMode != AreasFK || strings.Contains(file(t, fs, "README.md"), "not grouped") {
		t.Errorf("forced fk: %+v", res)
	}
	if _, err := Compile(context.Background(), &fakeSource{fixture()}, NewMemFS(), Options{Areas: "graph"}); err == nil {
		t.Error("unknown areas mode accepted")
	}
}

func TestFamilies(t *testing.T) {
	cols := func(names ...string) []db.ColumnData {
		var out []db.ColumnData
		for _, n := range names {
			out = append(out, col(n, "TEXT"))
		}
		return out
	}
	var tables []db.TableSchema
	add := func(name string, c []db.ColumnData) {
		tables = append(tables, db.TableSchema{TableName: name, Columns: c})
	}
	for _, d := range []string{"20170101", "20170102", "20170103"} {
		add("S.events_"+d, cols("a", "b"))
	}
	for _, y := range []string{"2015", "2016", "2017", "2018"} {
		add("S.ACS"+y, cols("geo", "pop"))
	}
	add("S.logs_2019", cols("x"))
	add("S.logs_2020", cols("x"))
	add("S.logs_2021", cols("x", "y")) // other columns: not merged
	add("S.part_00001", cols("v"))
	add("S.part_00002", cols("v"))
	add("S.part_00003", cols("v"))
	add("T.events_20170101", cols("a", "b")) // other schema prefix
	add("S.v_123", cols("q"))
	add("S.v_456", cols("q"))
	add("S.v_789", cols("q")) // any digit run may vary: a family
	add("S.2015", cols("z"))
	add("S.2016", cols("z"))
	add("S.2017", cols("z")) // no letters in the table's own name
	// Digits in the middle (year and span): COUNTY_<YYYY>_<N>YR.
	add("S.COUNTY_2015_1YR", cols("geo", "pop"))
	add("S.COUNTY_2016_1YR", cols("geo", "pop"))
	add("S.COUNTY_2016_5YR", cols("geo", "pop"))
	// A digit run that is the same for every member stays literal.
	add("S.CD115_2017", cols("d"))
	add("S.CD115_2018", cols("d"))
	add("S.CD115_2019", cols("d"))
	// Columns reordered, or one of 20 missing (Jaccard 0.95), still one family;
	// half the columns different (Jaccard 0.33) is not.
	var twenty []string
	for i := 0; i < 20; i++ {
		twenty = append(twenty, fmt.Sprintf("c%02d", i))
	}
	reversed := slices.Clone(twenty)
	slices.Reverse(reversed)
	add("S.TRACT_2010", cols(twenty...))
	add("S.TRACT_2011", cols(reversed...))
	add("S.TRACT_2012", cols(twenty[1:]...))
	add("S.TRACT_2013", cols(append(slices.Clone(twenty[:10]), "x0", "x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8", "x9")...))

	m, _ := buildGraph(tables, "")
	fams, of := findFamilies(m)
	var got []string
	for _, f := range fams {
		got = append(got, fmt.Sprintf("%s=%d", f.Pattern, len(f.Members)))
	}
	want := []string{"S.ACS<YYYY>=4", "S.CD115_<YYYY>=3", "S.COUNTY_<YYYY>_<N>YR=3", "S.TRACT_<YYYY>=3", "S.events_<YYYYMMDD>=3", "S.part_<N>=3", "S.v_<N>=3"}
	if !slices.Equal(got, want) {
		t.Fatalf("families %v, want %v", got, want)
	}
	if of["T.events_20170101"] != nil || of["S.logs_2019"] != nil || of["S.events_20170102"].rep() != "S.events_20170101" {
		t.Error("family membership")
	}

	// Same name pattern, other columns: the second family's pattern is made unique.
	tables = nil
	for _, y := range []string{"2015", "2016", "2017"} {
		add("x_"+y, cols("a"))
	}
	for _, y := range []string{"2018", "2019", "2020"} {
		add("x_"+y, cols("b"))
	}
	m, _ = buildGraph(tables, "")
	fams, _ = findFamilies(m)
	if len(fams) != 2 || fams[0].Pattern != "x_<YYYY>" || fams[1].Pattern != "x_<YYYY>#2" {
		t.Fatalf("duplicate patterns: %+v %+v", fams[0], fams[1])
	}
}

// groupDescriber answers purpose requests like fakeDescriber and grouping
// requests with areas made by group.
type groupDescriber struct {
	fakeDescriber
	group  func(entries []GroupEntry) []ResponseArea
	groups int // grouping requests seen
}

func (g *groupDescriber) Describe(ctx context.Context, reqs []Request) (map[string]Response, error) {
	out, _ := g.fakeDescriber.Describe(ctx, reqs)
	for _, r := range reqs {
		if r.Kind == KindGrouping {
			g.groups++
			out[r.ID] = Response{Areas: g.group(r.Entries)}
		}
	}
	return out, nil
}

func TestPurposePacking(t *testing.T) {
	long := strings.Repeat("word ", 40)
	var tables []db.TableSchema
	for i := 0; i < 30; i++ {
		var cs []db.ColumnData
		for j := 0; j < 100; j++ {
			c := col(fmt.Sprintf("c%03d", j), "TEXT")
			c.SemanticHint = long
			cs = append(cs, c)
		}
		tables = append(tables, db.TableSchema{TableName: fmt.Sprintf("W.wide_%c", 'a'+i), Columns: cs})
	}
	for _, d := range []string{"20160801", "20160802", "20160803", "20160804"} {
		tables = append(tables, db.TableSchema{TableName: "GA.ga_sessions_" + d, Columns: []db.ColumnData{col("visitId", "INTEGER")}})
	}
	tables[0].Intent = "Table W.wide_a with 100 columns, covering: word word" // placeholder: still needs a purpose

	d := &groupDescriber{group: func([]GroupEntry) []ResponseArea { return nil }}
	fs := NewMemFS()
	res := compile(t, tables, fs, Options{LLM: true, Describer: d, Areas: "llm"})
	var purposeReqs []Request
	asked := map[string]int{}
	for _, r := range d.requests {
		if r.Kind != KindPurposes {
			continue
		}
		purposeReqs = append(purposeReqs, r)
		if tok := EstimateTokens(r.Prompt); tok > maxPurposePromptTokens && len(r.Tables) > 1 {
			t.Errorf("%s: %d tokens with %d tables", r.ID, tok, len(r.Tables))
		}
		for _, tb := range r.Tables {
			asked[tb.Name]++
			if len(tb.Columns) > maxBriefColumns {
				t.Errorf("%s shows %d columns", tb.Name, len(tb.Columns))
			}
			if strings.HasPrefix(tb.Name, "W.") && (tb.MoreColumns != 60 || !strings.Contains(r.Prompt, "- +60 more columns")) {
				t.Errorf("%s: more columns %d", tb.Name, tb.MoreColumns)
			}
			for _, c := range tb.Columns {
				if len([]rune(c.Description)) > maxBriefDescRunes {
					t.Errorf("%s.%s description %d runes", tb.Name, c.Name, len([]rune(c.Description)))
				}
			}
		}
	}
	if len(purposeReqs) < 2 {
		t.Fatalf("30 wide tables packed into %d request(s)", len(purposeReqs))
	}
	if asked["GA.ga_sessions_20160801"] != 1 || asked["GA.ga_sessions_20160802"] != 0 || asked["W.wide_a"] != 1 {
		t.Fatalf("asked %v", asked)
	}
	for _, d := range []string{"20160801", "20160802", "20160804"} {
		n := "GA.ga_sessions_" + d
		var st ManifestTable
		readManifest(t, fs, func(m *Manifest) { st = m.Tables[n] })
		if st.Purpose != "Holds GA.ga_sessions_20160801." || !st.LLMDone {
			t.Errorf("%s: %+v", n, st)
		}
	}
	if res.LLM.Requests != len(purposeReqs)+1 {
		t.Errorf("estimate counts %d requests, want %d", res.LLM.Requests, len(purposeReqs)+1)
	}

	// A new partition gets the family purpose with no LLM call.
	d.requests = nil
	tables = append(tables, db.TableSchema{TableName: "GA.ga_sessions_20160805", Columns: []db.ColumnData{col("visitId", "INTEGER")}})
	compile(t, tables, fs, Options{LLM: true, Describer: d, Areas: "llm"})
	for _, r := range d.requests {
		if r.Kind == KindPurposes {
			t.Errorf("asked again: %s %d tables", r.ID, len(r.Tables))
		}
	}
	if p := file(t, fs, "ga_ga_sessions_20160805/ga_ga_sessions_20160805.md"); !strings.Contains(p, "Purpose: Holds GA.ga_sessions_20160801. (written by the LLM pass)") {
		t.Errorf("new partition lacks the family purpose:\n%s", p)
	}
}

func readManifest(t *testing.T, fs *MemFS, f func(*Manifest)) {
	t.Helper()
	m := newManifest()
	if err := json.Unmarshal(fs.Files[ManifestPath], m); err != nil {
		t.Fatal(err)
	}
	f(m)
}

func TestGroupingPass(t *testing.T) {
	d := &groupDescriber{group: func(entries []GroupEntry) []ResponseArea {
		return []ResponseArea{
			{Name: "Web Sessions", Summary: "Google Analytics sessions by day.", Tables: []string{"ga.GA_SESSIONS_<yyyymmdd>", "no.such_table"}},
			{Name: "Census Counts", Summary: "Population by area and year.", Tables: []string{"CENSUS.state<YYYY>", "census.county_2015_5yr", "CENSUS.county_2016_5yr"}},
			{Name: "Census Counts", Summary: "Duplicate name.", Tables: []string{"CENSUS.county_2015_5yr", "CENSUS.county_2017_5yr"}}, // first assignment wins
			{Name: "Empty", Tables: []string{"nothing"}},
			{Name: "Misc A", Summary: "One table.", Tables: []string{"MISC.table_a"}},
		}
	}}
	fs := NewMemFS()
	res := compile(t, noFKTables(), fs, Options{LLM: true, Describer: d})
	if res.AreasMode != AreasLLM || !res.Grouped || d.groups != 1 || d.calls != 2 {
		t.Fatalf("result %+v, grouping requests %d, calls %d", res, d.groups, d.calls)
	}
	var g *Grouping
	readManifest(t, fs, func(m *Manifest) { g = m.Grouping })
	var slugs []string
	for s := range g.Areas {
		slugs = append(slugs, s)
	}
	slices.Sort(slugs)
	if !slices.Equal(slugs, []string{"census_counts", "census_counts-2", "misc_a", "web_sessions"}) {
		t.Fatalf("slugs %v", slugs)
	}
	if got := g.Areas["web_sessions"].Tables; len(got) != 5 || got[0] != "GA.ga_sessions_20160801" {
		t.Errorf("family not expanded: %v", got)
	}
	if got := g.Areas["census_counts"].Tables; len(got) != 5 {
		t.Errorf("census: %v", got)
	}
	if got := g.Areas["census_counts-2"].Tables; !slices.Equal(got, []string{"CENSUS.county_2017_5yr"}) {
		t.Errorf("first assignment should win: %v", got)
	}
	if res.Areas != 5 || res.MultiAreas != 3 || res.SingleAreas != 2 {
		t.Errorf("areas %+v", res)
	}
	readme := file(t, fs, "README.md")
	for _, s := range []string{"chosen by the LLM pass", "- web_sessions/ (5 tables): Web Sessions: Google Analytics sessions by day.", "- unassigned/ (18 tables): Unassigned"} {
		if !strings.Contains(readme, s) {
			t.Errorf("README lacks %q:\n%s", s, readme)
		}
	}
	area := file(t, fs, "web_sessions/_area.md")
	if !strings.Contains(area, "# Area web_sessions: Web Sessions") || !strings.Contains(area, "- GA.ga_sessions_<YYYYMMDD>: family of 5 tables with the same columns, [GA.ga_sessions_20160801](ga_ga_sessions_20160801.md) … [GA.ga_sessions_20160805](ga_ga_sessions_20160805.md)") {
		t.Errorf("area page:\n%s", area)
	}
	if !fs.Exists("misc_a/misc_table_a.md") || !strings.Contains(file(t, fs, "misc_a/misc_table_a.md"), "Area: own area") {
		t.Error("single-member area")
	}
	if !fs.Exists("unassigned/_area.md") || !fs.Exists("unassigned/misc_table_b.md") {
		t.Errorf("unassigned area: %v", fs.Paths())
	}
	// The fallback pages moved, notes and all, and no old page is left.
	if fs.Exists("ga_ga_sessions_20160801/ga_ga_sessions_20160801.md") {
		t.Error("old page left")
	}

	// Recompile without the LLM: grouping reused, nothing written.
	writes := fs.Writes
	res = compile(t, noFKTables(), fs, Options{})
	if !res.Grouped || res.GroupingStale || fs.Writes != writes {
		t.Fatalf("reuse: %+v, %d writes", res, fs.Writes-writes)
	}
	// With --llm and nothing new, no grouping request either.
	compile(t, noFKTables(), fs, Options{LLM: true, Describer: d})
	if d.groups != 1 {
		t.Fatalf("grouped again: %d", d.groups)
	}

	// A new table goes to unassigned; a dropped one leaves its area.
	setNotes(t, fs, "web_sessions/ga_ga_sessions_20160802.md", "\nmy note\n")
	var next []db.TableSchema
	for _, tb := range noFKTables() {
		if tb.TableName != "MISC.table_a" {
			next = append(next, tb)
		}
	}
	next = append(next, db.TableSchema{TableName: "NEW.thing", Columns: []db.ColumnData{col("id", "INTEGER")}})
	res = compile(t, next, fs, Options{})
	if !res.Grouped || !res.GroupingStale || !fs.Exists("unassigned/new_thing.md") || fs.Exists("misc_a/misc_table_a.md") {
		t.Fatalf("new/dropped table: %+v %v", res, fs.Paths())
	}
	if !strings.HasSuffix(file(t, fs, "web_sessions/ga_ga_sessions_20160802.md"), "\n## Notes\n\nmy note\n") {
		t.Error("notes lost")
	}

	// --regroup asks again and places the new table.
	d.group = func(entries []GroupEntry) []ResponseArea {
		var all []string
		for _, e := range entries {
			all = append(all, e.Name)
		}
		return []ResponseArea{{Name: "Everything", Summary: "All of it.", Tables: all}}
	}
	res = compile(t, next, fs, Options{LLM: true, Describer: d, Regroup: true})
	if d.groups != 2 || res.Areas != 1 || !fs.Exists("everything/new_thing.md") || fs.Exists("unassigned/new_thing.md") {
		t.Fatalf("regroup: %d grouping requests, %+v %v", d.groups, res, fs.Paths())
	}
	if !strings.HasSuffix(file(t, fs, "everything/ga_ga_sessions_20160802.md"), "\n## Notes\n\nmy note\n") {
		t.Error("notes lost on regroup")
	}
}

func TestGroupingPromptEntries(t *testing.T) {
	d := &groupDescriber{group: func([]GroupEntry) []ResponseArea { return nil }}
	compile(t, noFKTables(), NewMemFS(), Options{LLM: true, Describer: d})
	var g *Request
	for i := range d.requests {
		if d.requests[i].Kind == KindGrouping {
			g = &d.requests[i]
		}
	}
	if g == nil || len(g.Entries) != 30-5-3-3+3 {
		t.Fatalf("grouping request %+v", g)
	}
	for _, s := range []string{"- GA.ga_sessions_<YYYYMMDD> ×5: Holds GA.ga_sessions_20160801.", "- MISC.table_a: Holds MISC.table_a.", `{"areas": [`} {
		if !strings.Contains(g.Prompt, s) {
			t.Errorf("prompt lacks %q:\n%s", s, g.Prompt)
		}
	}
}

func TestRootBudgetLLMAreas(t *testing.T) {
	var tables []db.TableSchema
	for i := 0; i < 400; i++ {
		tables = append(tables, db.TableSchema{TableName: fmt.Sprintf("SCHEMA_WITH_A_LONG_NAME.table_number_%03d", i), Columns: []db.ColumnData{pk("id"), col(fmt.Sprintf("c%03d", i), "TEXT")}})
	}
	d := &groupDescriber{group: func(entries []GroupEntry) []ResponseArea {
		var out []ResponseArea
		for i := 0; i < 40; i++ {
			a := ResponseArea{Name: fmt.Sprintf("Extraordinarily Long Area Name %02d", i),
				Summary: "A long summary sentence that goes on to describe everything about these tables in detail."}
			for j := i * 10; j < i*10+10; j++ {
				a.Tables = append(a.Tables, entries[j].Name)
			}
			out = append(out, a)
		}
		return out
	}}
	fs := NewMemFS()
	res := compile(t, tables, fs, Options{LLM: true, Describer: d})
	if res.Areas != 40 || res.RootTokens > RootBudgetTokens {
		t.Fatalf("%d areas, README %d tokens (budget %d)", res.Areas, res.RootTokens, RootBudgetTokens)
	}
	readme := file(t, fs, "README.md")
	for i := 0; i < 40; i++ {
		if !strings.Contains(readme, fmt.Sprintf("- extraordinarily_long_area_name_%02d/ (10 tables): Extraordinarily", i)) {
			t.Errorf("README lacks area %d:\n%s", i, readme)
			break
		}
	}
}

func TestDryRunEstimatesBothPasses(t *testing.T) {
	fs := NewMemFS()
	res := compile(t, noFKTables(), fs, Options{DryRun: true, Model: "claude-haiku-5-5", Batch: true})
	if len(fs.Files) != 0 {
		t.Fatalf("dry run wrote %v", fs.Paths())
	}
	g := res.LLMGrouping
	// 30 tables need purposes after families: 1 + 3 + 3*... packed in one request.
	if g.Requests != 1 || g.InputTokens < 25*24 || res.LLM.Requests != 2 || res.LLM.CostUSD <= g.CostUSD || res.LLM.InputTokens <= g.InputTokens {
		t.Fatalf("estimate %+v, grouping %+v", res.LLM, g)
	}
	// FK schema: no grouping pass.
	res = compile(t, fixture(), NewMemFS(), Options{DryRun: true, Model: "claude-haiku-5-5"})
	if res.LLMGrouping.Requests != 0 || res.LLM.Requests != 3 {
		t.Fatalf("fk estimate %+v", res.LLM)
	}
}
