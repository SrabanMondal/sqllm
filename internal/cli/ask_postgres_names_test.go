package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
)

func TestSQLName(t *testing.T) {
	for in, want := range map[string]string{
		"cname": "cname", "AvgScrRead": `"AvgScrRead"`, "County Name": `"County Name"`,
		"order": `"order"`, "2nd_try": `"2nd_try"`, `a"b`: `"a""b"`,
	} {
		if got := sqlName("postgres", in); got != want {
			t.Errorf("sqlName(postgres, %q) = %s, want %s", in, got, want)
		}
		if got := sqlName("sqlite", in); got != in {
			t.Errorf("sqlName(sqlite, %q) = %s", in, got)
		}
	}
}

func postgresNamesTable() db.TableSchema {
	return db.TableSchema{TableName: "Scores", Columns: []db.ColumnData{
		{Name: "AvgScrRead", Type: "bigint"},
		{Name: "cds", Type: "text", IsForeignKey: true, RefTable: "schools", RefColumn: "CDSCode"},
	}, ForeignKeys: []db.ForeignKey{{FromTable: "Scores", FromColumn: "cds", ToTable: "schools", ToColumn: "CDSCode"}}}
}

func TestRenderTableQuotesPostgresNames(t *testing.T) {
	pg := renderTableContext(postgresNamesTable(), nil, tableRenderOptions{DBType: "postgres"})
	for _, want := range []string{`-- Table: "Scores"`, `  - "AvgScrRead" (bigint)`, `  - cds (text) FK→schools."CDSCode"`, `  - cds → schools."CDSCode"`} {
		if !strings.Contains(pg, want) {
			t.Errorf("missing %q in:\n%s", want, pg)
		}
	}
	// The SQLite text, which the benchmarks were run with, has no quotes.
	if lite := renderTableContext(postgresNamesTable(), nil, tableRenderOptions{DBType: "sqlite"}); strings.Contains(lite, `"`) {
		t.Errorf("quotes in SQLite schema:\n%s", lite)
	}
	if strings.Contains(agentSystemPrompt("sqlite"), "double quotes") || !strings.Contains(agentSystemPrompt("postgres"), "double quotes") {
		t.Error("the quoting rule belongs in the PostgreSQL prompt only")
	}
}

func TestQueryErrorTextNamesTheRightSpelling(t *testing.T) {
	tables := []db.TableSchema{postgresNamesTable()}
	for _, tc := range []struct{ dbType, err, want string }{
		{"postgres", `pq: column "avgscrread" does not exist at column 12 (42703)`, `write "AvgScrRead"`},
		{"postgres", `pq: column s.avgscrread does not exist (42703)`, `write "AvgScrRead"`},
		{"postgres", `pq: relation "scores" does not exist (42P01)`, `write "Scores"`},
	} {
		if got := queryErrorText(tc.dbType, tables, errors.New(tc.err)); !strings.HasPrefix(got, tc.err) || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q", tc.err, got)
		}
	}
	for _, tc := range [][2]string{
		{"postgres", `pq: column "nothing" does not exist (42703)`},
		{"postgres", `pq: syntax error at or near "FORM"`},
		{"sqlite", `no such column: avgscrread`},
	} {
		if got := queryErrorText(tc[0], tables, errors.New(tc[1])); got != tc[1] {
			t.Errorf("%s: changed to %q", tc[1], got)
		}
	}
}
