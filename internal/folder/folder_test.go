package folder

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
)

type fakeSource struct{ tables []db.TableSchema }

func (f *fakeSource) GetTables() ([]db.TableSchema, error) {
	out := make([]db.TableSchema, len(f.tables))
	copy(out, f.tables)
	return out, nil
}

// recordFS records the paths written.
type recordFS struct {
	*MemFS
	written []string
}

func (r *recordFS) WriteFile(name string, data []byte) error {
	r.written = append(r.written, name)
	return r.MemFS.WriteFile(name, data)
}

func col(name, typ string) db.ColumnData { return db.ColumnData{Name: name, Type: typ} }

func pk(name string) db.ColumnData {
	return db.ColumnData{Name: name, Type: "INTEGER", PrimaryKey: true, NotNull: true}
}

func fk(from, col, to, toCol string) db.ForeignKey {
	return db.ForeignKey{FromTable: from, FromColumn: col, ToTable: to, ToColumn: toCol}
}

func prof(distinct int64, vals ...string) *db.ColumnProfile {
	p := &db.ColumnProfile{Privacy: db.PrivacySamplesUnmasked, SampledRows: 100, TableRows: 100, DistinctCount: distinct}
	for _, v := range vals {
		p.TopValues = append(p.TopValues, db.ValueCount{Value: v, Count: 10})
	}
	if len(vals) > 0 {
		p.Min, p.Max = vals[0], vals[len(vals)-1]
	}
	return p
}

// fixture: two connected areas (sales: 4 tables; hr: 2 tables, one self
// reference), three single tables and one archive-style copy of orders.
func fixture() []db.TableSchema {
	status := col("status", "TEXT")
	status.Profile = prof(3, "F", "N", "P")
	email := col("email", "TEXT")
	email.Profile = prof(100, "ann@example.com", "bob@example.com")
	code := col("code", "TEXT")
	code.Profile = prof(2, "IN", "US")
	return []db.TableSchema{
		{TableName: "customers", Intent: "People who buy things.", Columns: []db.ColumnData{pk("id"), col("name", "TEXT"), email}},
		{TableName: "orders", Columns: []db.ColumnData{pk("id"), col("customer_id", "INTEGER"), status, col("total", "REAL")},
			ForeignKeys: []db.ForeignKey{fk("orders", "customer_id", "customers", "id")}},
		{TableName: "order_items", Columns: []db.ColumnData{pk("id"), col("order_id", "INTEGER"), col("product_id", "INTEGER")},
			ForeignKeys: []db.ForeignKey{fk("order_items", "order_id", "orders", "id"), fk("order_items", "product_id", "products", "id")}},
		{TableName: "products", Columns: []db.ColumnData{pk("id"), col("title", "TEXT")}},
		{TableName: "orders_archive_2019", Columns: []db.ColumnData{pk("id"), col("customer_id", "INTEGER"), col("status", "TEXT"), col("total", "REAL")}},
		{TableName: "employees", Columns: []db.ColumnData{pk("id"), col("dept_id", "INTEGER"), col("manager_id", "INTEGER")},
			ForeignKeys: []db.ForeignKey{fk("employees", "dept_id", "departments", "id"), fk("employees", "manager_id", "employees", "id")}},
		{TableName: "departments", Columns: []db.ColumnData{pk("id"), col("name", "TEXT")}},
		{TableName: "audit_log", Columns: []db.ColumnData{pk("id"), col("event", "TEXT")}},
		{TableName: "settings", Columns: []db.ColumnData{col("key", "TEXT"), col("value", "TEXT")}},
		{TableName: "country_codes", Columns: []db.ColumnData{pk("id"), code}},
	}
}

func compile(t *testing.T, tables []db.TableSchema, out FS, opt Options) *Result {
	t.Helper()
	if opt.Database == "" {
		opt.Database = "shop"
	}
	res, err := Compile(context.Background(), &fakeSource{tables}, out, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func file(t *testing.T, fs *MemFS, p string) string {
	t.Helper()
	b, ok := fs.Files[p]
	if !ok {
		t.Fatalf("missing %s; have %v", p, fs.Paths())
	}
	return string(b)
}

func TestLayout(t *testing.T) {
	fs := NewMemFS()
	res := compile(t, fixture(), fs, Options{})
	want := []string{
		".sqllm-folder.json", "README.md", "_areas.md", "_glossary.md", "_joins.md",
		"audit_log/audit_log.md", "country_codes/country_codes.md",
		"departments/_area.md", "departments/departments.md", "departments/employees.md",
		"order_items/_area.md", "order_items/customers.md", "order_items/order_items.md", "order_items/orders.md", "order_items/products.md",
		"orders_archive_2019/orders_archive_2019.md", "settings/settings.md",
	}
	if got := fs.Paths(); !slices.Equal(got, want) {
		t.Fatalf("paths:\n got %v\nwant %v", got, want)
	}
	if res.Tables != 10 || res.Areas != 6 || res.MultiAreas != 2 || res.SingleAreas != 4 {
		t.Fatalf("counts: %+v", res)
	}
	readme := file(t, fs, "README.md")
	for _, s := range []string{GeneratedMarker, "# shop", "10 tables in 6 areas", "[order_items/](order_items/_area.md) 4 tables: order_items (hub)", "\n## Notes\n"} {
		if !strings.Contains(readme, s) {
			t.Errorf("README lacks %q:\n%s", s, readme)
		}
	}
	page := file(t, fs, "order_items/orders.md")
	for _, s := range []string{
		"# orders", "Area: [order_items](_area.md)",
		"| customer_id | INTEGER | yes | FK → customers.id |",
		"- out: orders.customer_id → [customers](customers.md).id",
		"- in: [order_items](order_items.md).order_id → orders.id",
		"SELECT id, customer_id, status, total FROM orders LIMIT 5;",
	} {
		if !strings.Contains(page, s) {
			t.Errorf("orders.md lacks %q:\n%s", s, page)
		}
	}
	area := file(t, fs, "order_items/_area.md")
	if !strings.Contains(area, "Key tables: order_items (2 links), orders (2 links), customers (1 link).") {
		t.Errorf("area page:\n%s", area)
	}
	if !strings.Contains(file(t, fs, "order_items/customers.md"), "Purpose: People who buy things.") {
		t.Error("stored description not shown")
	}
}

func TestJoinsAndPaths(t *testing.T) {
	fs := NewMemFS()
	compile(t, fixture(), fs, Options{})
	j := file(t, fs, "_joins.md")
	for _, s := range []string{
		"## order_items\n\nEdges:\n- order_items.order_id = orders.id\n- order_items.product_id = products.id\n- orders.customer_id = customers.id\n",
		"- customers → order_items: orders.customer_id = customers.id, order_items.order_id = orders.id\n",
		"- customers → products: orders.customer_id = customers.id, order_items.order_id = orders.id, order_items.product_id = products.id\n",
		"- orders → products: order_items.order_id = orders.id, order_items.product_id = products.id\n",
		"## departments\n\nEdges:\n- employees.dept_id = departments.id\n- employees.manager_id = employees.id\n",
	} {
		if !strings.Contains(j, s) {
			t.Errorf("_joins.md lacks %q:\n%s", s, j)
		}
	}
	if strings.Contains(j, "customers → orders:") {
		t.Error("directly linked pair listed as a path")
	}
}

func TestSimilarTables(t *testing.T) {
	fs := NewMemFS()
	compile(t, fixture(), fs, Options{})
	want := "orders_archive_2019 looks like a copy of orders (same 4 columns)"
	for _, p := range []string{"order_items/orders.md", "orders_archive_2019/orders_archive_2019.md"} {
		if !strings.Contains(file(t, fs, p), want) {
			t.Errorf("%s lacks %q", p, want)
		}
	}
	if !strings.Contains(file(t, fs, "order_items/orders.md"), want+". Use orders unless the question asks for orders_archive_2019.") {
		t.Error("similar note lacks the use-the-original line")
	}
	// A single copy does not make its area a look-alike of the other.
	if strings.Contains(file(t, fs, "README.md"), "LOOK-ALIKE") {
		t.Error("fixture README marks a look-alike area")
	}
	// No note between unrelated names, even with equal columns.
	if strings.Contains(file(t, fs, "audit_log/audit_log.md"), "Similar tables") {
		t.Error("audit_log has a similar-table note")
	}
	if !shareStem(nameTokens("stg_frpm"), nameTokens("frpm")) || shareStem(nameTokens("orders"), nameTokens("customers")) {
		t.Error("shareStem")
	}
}

// A whole imported set of tables (races_f1, drivers_f1 beside races,
// drivers) is marked as a look-alike area on the map, and each page's note
// gives both row counts and says which table to use.
func TestLookAlikeArea(t *testing.T) {
	withRows := func(c db.ColumnData, rows int64) db.ColumnData {
		c.Profile = &db.ColumnProfile{Privacy: db.PrivacySamplesUnmasked, SampledRows: rows, TableRows: rows, DistinctCount: rows}
		return c
	}
	set := func(suffix string, rows int64) []db.TableSchema {
		races, drivers, results := "races"+suffix, "drivers"+suffix, "results"+suffix
		return []db.TableSchema{
			{TableName: races, Columns: []db.ColumnData{withRows(pk("raceId"), rows), col("name", "TEXT"), col("year", "INTEGER")}},
			{TableName: drivers, Columns: []db.ColumnData{withRows(pk("driverId"), rows), col("surname", "TEXT")}},
			{TableName: results, Columns: []db.ColumnData{withRows(pk("resultId"), rows), col("raceId", "INTEGER"), col("driverId", "INTEGER")},
				ForeignKeys: []db.ForeignKey{fk(results, "raceId", races, "raceId"), fk(results, "driverId", drivers, "driverId")}},
		}
	}
	tables := append(set("", 976), set("_f1", 500)...)
	fs := NewMemFS()
	compile(t, tables, fs, Options{})

	readme := file(t, fs, "README.md")
	want := "[results_f1/](results_f1/_area.md) 3 tables: LOOK-ALIKE of results/ (3 of 3 tables copy tables there; use results/ unless the question asks for these)"
	if !strings.Contains(readme, want) {
		t.Errorf("README lacks %q:\n%s", want, readme)
	}
	if strings.Count(readme, "LOOK-ALIKE") != 1 {
		t.Errorf("original area marked too:\n%s", readme)
	}
	if a := file(t, fs, "results_f1/_area.md"); !strings.Contains(a, "Original area: [results/](../results/_area.md).") {
		t.Errorf("area page:\n%s", a)
	}
	if !strings.Contains(file(t, fs, "_areas.md"), "— LOOK-ALIKE of results/") {
		t.Error("_areas.md lacks the look-alike mark")
	}
	note := "races_f1 looks like a copy of races (same 3 columns). Rows: races 976, races_f1 500. Use races unless the question asks for races_f1."
	if p := file(t, fs, "results/races.md"); !strings.Contains(p, note) {
		t.Errorf("races.md lacks %q:\n%s", note, p)
	}
}

func TestNotesKeptMovedAndRemoved(t *testing.T) {
	fs := NewMemFS()
	tables := fixture()
	compile(t, tables, fs, Options{})

	notes := "\nOrders are never deleted.\n\n- ask finance before using `total`\r\n"
	setNotes(t, fs, "order_items/orders.md", notes)
	setNotes(t, fs, "settings/settings.md", "\nkeep me\n")
	setNotes(t, fs, "audit_log/audit_log.md", "\naudit notes\n")
	setNotes(t, fs, "README.md", "\nroot notes\n")

	// orders gains a column; settings is dropped; audit_log joins the hr area.
	var next []db.TableSchema
	for _, tb := range tables {
		switch tb.TableName {
		case "orders":
			tb.Columns = append(tb.Columns, col("placed_at", "TEXT"))
		case "settings":
			continue
		case "audit_log":
			tb.Columns = append(tb.Columns, col("employee_id", "INTEGER"))
			tb.ForeignKeys = []db.ForeignKey{fk("audit_log", "employee_id", "employees", "id")}
		}
		next = append(next, tb)
	}
	res := compile(t, next, fs, Options{})

	orders := file(t, fs, "order_items/orders.md")
	if !strings.Contains(orders, "placed_at") || !strings.HasSuffix(orders, "\n## Notes\n"+notes) {
		t.Fatalf("orders.md notes not kept byte for byte:\n%q", orders)
	}
	if fs.Exists("settings/settings.md") {
		t.Error("dropped table page still in place")
	}
	if !strings.HasSuffix(file(t, fs, "_removed/settings.md"), "\n## Notes\n\nkeep me\n") || res.Removed != 1 {
		t.Errorf("dropped table not moved to _removed/ (removed=%d)", res.Removed)
	}
	if fs.Exists("audit_log/audit_log.md") {
		t.Error("moved table left its old page")
	}
	// The hr area's hub is now employees (2 links), so its folder is renamed
	// and all three pages move; the old area page had no notes and goes.
	if !strings.HasSuffix(file(t, fs, "employees/audit_log.md"), "\n## Notes\n\naudit notes\n") || res.Moved != 3 || res.Deleted != 1 {
		t.Errorf("moved table lost its notes (moved=%d, deleted=%d)", res.Moved, res.Deleted)
	}
	if fs.Exists("departments/_area.md") || !fs.Exists("employees/_area.md") || !fs.Exists("employees/departments.md") {
		t.Errorf("hr area not renamed: %v", fs.Paths())
	}
	if !strings.HasSuffix(file(t, fs, "README.md"), "\n## Notes\n\nroot notes\n") {
		t.Error("README notes lost")
	}
}

func setNotes(t *testing.T, fs *MemFS, p, notes string) {
	t.Helper()
	s := file(t, fs, p)
	i := strings.Index(s, "\n## Notes\n")
	fs.Files[p] = []byte(s[:i] + "\n## Notes\n" + notes)
}

func TestIncremental(t *testing.T) {
	mem := NewMemFS()
	compile(t, fixture(), mem, Options{})
	before := mem.Writes
	if before == 0 {
		t.Fatal("first compile wrote nothing")
	}
	compile(t, fixture(), mem, Options{})
	if mem.Writes != before {
		t.Fatalf("second compile wrote %d files", mem.Writes-before)
	}

	// One table changes: only its page and the files that show it.
	rec := &recordFS{MemFS: mem}
	tables := fixture()
	for i := range tables {
		if tables[i].TableName == "departments" {
			tables[i].Intent = "Company departments."
		}
	}
	compile(t, tables, rec, Options{})
	slices.Sort(rec.written)
	want := []string{".sqllm-folder.json", "departments/_area.md", "departments/departments.md"}
	if !slices.Equal(rec.written, want) {
		t.Fatalf("written %v, want %v", rec.written, want)
	}
}

// Area lines that fill the budget right up to its edge: the single-table
// line written after them must still fit. Name lengths vary so that some
// run leaves almost no room after the last area line.
func TestRootBudgetLongAreaLines(t *testing.T) {
	for pad := 0; pad < 10; pad++ {
		var tables []db.TableSchema
		x := strings.Repeat("x", pad)
		for i := 0; i < 200; i++ {
			p := fmt.Sprintf("parent_%s_%03d", x, i)
			c := fmt.Sprintf("child_%s_%03d", x, i)
			tables = append(tables,
				db.TableSchema{TableName: p, Columns: []db.ColumnData{pk("id")}},
				db.TableSchema{TableName: c, Columns: []db.ColumnData{pk("id"), col("parent_id", "INTEGER")}, ForeignKeys: []db.ForeignKey{fk(c, "parent_id", p, "id")}})
		}
		for i := 0; i < 500; i++ {
			tables = append(tables, db.TableSchema{TableName: fmt.Sprintf("single_%03d", i), Columns: []db.ColumnData{pk("id")}})
		}
		res := compile(t, tables, NewMemFS(), Options{})
		if res.RootTokens > RootBudgetTokens {
			t.Fatalf("pad %d: README is %d tokens, budget %d", pad, res.RootTokens, RootBudgetTokens)
		}
	}
}

func TestRootBudgetLargeSchema(t *testing.T) {
	var tables []db.TableSchema
	for i := 0; i < 300; i++ { // 300 two-table areas
		p, c := fmt.Sprintf("parent_%03d", i), fmt.Sprintf("child_%03d", i)
		tables = append(tables,
			db.TableSchema{TableName: p, Columns: []db.ColumnData{pk("id"), col("label", "TEXT")}},
			db.TableSchema{TableName: c, Columns: []db.ColumnData{pk("id"), col("parent_id", "INTEGER")}, ForeignKeys: []db.ForeignKey{fk(c, "parent_id", p, "id")}})
	}
	for i := 0; i < 400; i++ {
		tables = append(tables, db.TableSchema{TableName: fmt.Sprintf("standalone_table_number_%03d", i), Columns: []db.ColumnData{pk("id")}})
	}
	fs := NewMemFS()
	res := compile(t, tables, fs, Options{})
	readme := file(t, fs, "README.md")
	if res.Tables != 1000 || res.RootTokens != EstimateTokens(readme) {
		t.Fatalf("result %+v", res)
	}
	if res.RootTokens > RootBudgetTokens {
		t.Fatalf("README is %d tokens, budget %d", res.RootTokens, RootBudgetTokens)
	}
	for _, s := range []string{"more multi-table areas, see `_areas.md`", "400 single-table areas", "more, see `_areas.md`"} {
		if !strings.Contains(readme, s) {
			t.Errorf("README lacks %q", s)
		}
	}
	if n := strings.Count(file(t, fs, "_areas.md"), "\n- "); n != 700 {
		t.Errorf("_areas.md lists %d areas, want 700", n)
	}
}

func TestPrivacyModes(t *testing.T) {
	cases := []struct {
		mode      string
		want, not []string
	}{
		{db.PrivacySamples, []string{"personal data, values hidden", "'F', 'N', 'P'"}, []string{"ann@example.com"}},
		{db.PrivacySamplesUnmasked, []string{"ann@example.com", "'F', 'N', 'P'"}, nil},
		{db.PrivacyShape, []string{"3 distinct values", "100 distinct"}, []string{"ann@example.com", "'F'", "'IN'"}},
		{db.PrivacySchema, nil, []string{"ann@example.com", "'F'", "distinct values", "100 distinct"}},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			fs := NewMemFS()
			compile(t, fixture(), fs, Options{Privacy: tc.mode})
			var all strings.Builder
			for _, p := range fs.Paths() {
				all.Write(fs.Files[p])
			}
			for _, s := range tc.want {
				if !strings.Contains(all.String(), s) {
					t.Errorf("%s: missing %q", tc.mode, s)
				}
			}
			for _, s := range tc.not {
				if strings.Contains(all.String(), s) {
					t.Errorf("%s: shows %q", tc.mode, s)
				}
			}
		})
	}
}

// fakeDescriber answers every request from the table names and counts calls.
type fakeDescriber struct {
	calls    int
	requests []Request
}

func (f *fakeDescriber) Describe(_ context.Context, reqs []Request) (map[string]Response, error) {
	f.calls++
	f.requests = append(f.requests, reqs...)
	out := map[string]Response{}
	for _, r := range reqs {
		resp := Response{Purposes: map[string]string{}, Glossary: map[string]map[string]string{}}
		if r.AreaSlug != "" {
			resp.AreaName = "area " + r.AreaSlug
			resp.Summary = "About " + r.AreaSlug + "."
		}
		for _, tb := range r.Tables {
			resp.Purposes[tb.Name] = "Holds " + tb.Name + "."
			for _, c := range tb.Columns {
				for _, code := range c.Codes {
					if resp.Glossary[tb.Name] == nil {
						resp.Glossary[tb.Name] = map[string]string{}
					}
					resp.Glossary[tb.Name][strings.Trim(code, "'")] = "meaning of " + code
				}
			}
		}
		out[r.ID] = resp
	}
	return out, nil
}

func TestLLMPassAndReuse(t *testing.T) {
	fs := NewMemFS()
	d := &fakeDescriber{}
	res := compile(t, fixture(), fs, Options{LLM: true, Describer: d, Model: "claude-haiku-5-5"})
	// 2 multi-table areas + one group of single tables.
	if d.calls != 1 || len(d.requests) != 3 || res.LLM.Requests != 3 {
		t.Fatalf("calls %d, requests %d", d.calls, len(d.requests))
	}
	for _, r := range d.requests {
		if !strings.Contains(r.Prompt, "Return JSON") {
			t.Errorf("request %s has no prompt", r.ID)
		}
		for _, tb := range r.Tables {
			if tb.Name == "customers" && tb.NeedPurpose {
				t.Error("customers has a stored description but was asked for a purpose")
			}
		}
	}
	if !strings.Contains(file(t, fs, "README.md"), "4 tables: area order_items: About order_items.") {
		t.Errorf("README lacks the LLM area name:\n%s", file(t, fs, "README.md"))
	}
	if !strings.Contains(file(t, fs, "order_items/orders.md"), "Purpose: Holds orders. (written by the LLM pass)") {
		t.Error("LLM purpose not shown")
	}
	if !strings.Contains(file(t, fs, "order_items/customers.md"), "Purpose: People who buy things.\n") {
		t.Error("stored description replaced")
	}
	if !strings.Contains(file(t, fs, "_glossary.md"), "- F: meaning of 'F' (orders)") {
		t.Errorf("glossary meaning missing:\n%s", file(t, fs, "_glossary.md"))
	}
	if !strings.Contains(file(t, fs, ManifestPath), `"llm_purpose": "Holds orders."`) {
		t.Error("manifest does not record the LLM purpose")
	}

	// Same input: nothing to ask, nothing written; without --llm the LLM
	// text stays.
	writes := fs.Writes
	compile(t, fixture(), fs, Options{LLM: true, Describer: d})
	compile(t, fixture(), fs, Options{})
	if d.calls != 1 || fs.Writes != writes {
		t.Fatalf("reuse failed: calls %d, writes %d", d.calls, fs.Writes-writes)
	}

	// One table changes: only its area is asked again.
	tables := fixture()
	for i := range tables {
		if tables[i].TableName == "departments" {
			tables[i].Columns = append(tables[i].Columns, col("floor", "INTEGER"))
		}
	}
	d.requests = nil
	compile(t, tables, fs, Options{LLM: true, Describer: d})
	if d.calls != 2 || len(d.requests) != 1 || d.requests[0].AreaSlug != "departments" {
		t.Fatalf("expected one request for employees, got %+v", d.requests)
	}
}

func TestDryRun(t *testing.T) {
	fs := NewMemFS()
	res := compile(t, fixture(), fs, Options{DryRun: true, Model: "claude-haiku-5-5", Batch: true})
	e := res.LLM
	if len(fs.Files) != 0 {
		t.Fatalf("dry run wrote %v", fs.Paths())
	}
	if e.Requests != 3 || e.InputTokens <= 0 || e.OutputTokens <= 0 || !e.PriceKnown || e.CostUSD <= 0 || !e.Batch {
		t.Fatalf("estimate %+v", e)
	}
	full := compile(t, fixture(), NewMemFS(), Options{DryRun: true, Model: "claude-haiku-5-5"})
	if full.LLM.CostUSD <= e.CostUSD {
		t.Errorf("batch should cost less: %f vs %f", e.CostUSD, full.LLM.CostUSD)
	}
	if res.RootTokens <= 0 {
		t.Error("no README estimate")
	}
}

func TestDeterministic(t *testing.T) {
	a, b := NewMemFS(), NewMemFS()
	compile(t, fixture(), a, Options{})
	rev := fixture()
	slices.Reverse(rev)
	compile(t, rev, b, Options{})
	if !maps.EqualFunc(a.Files, b.Files, func(x, y []byte) bool { return string(x) == string(y) }) {
		t.Fatal("same schema in another order gave different files")
	}
}

func TestSlugs(t *testing.T) {
	for in, want := range map[string]string{"Order Items": "order_items", "_x": "x", "con": "con_", "%%": "table", "Ünïcode-1": "n_code-1"} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
	// Names that differ only by case get distinct folders.
	fs := NewMemFS()
	compile(t, []db.TableSchema{{TableName: "Users", Columns: []db.ColumnData{pk("id")}}, {TableName: "users", Columns: []db.ColumnData{pk("id")}}}, fs, Options{})
	if !fs.Exists("users/users.md") || !fs.Exists("users-2/users.md") {
		t.Fatalf("paths %v", fs.Paths())
	}
}

func TestSplitNotes(t *testing.T) {
	n, ok := splitNotes([]byte("a\r\n## Notes\r\nmine\r\n"))
	if !ok || n != "mine\r\n" {
		t.Fatalf("%q %v", n, ok)
	}
	if _, ok := splitNotes([]byte("no heading")); ok {
		t.Fatal("found a heading")
	}
}

func TestParseResponse(t *testing.T) {
	r, err := parseResponse("Sure:\n{\"area_name\": \"Sales\", \"purposes\": {\"a\": \"x\"}}\nDone")
	if err != nil || r.AreaName != "Sales" || r.Purposes["a"] != "x" {
		t.Fatalf("%+v %v", r, err)
	}
}
