package server

import (
	"fmt"
	"testing"
)

func rowsOf(pairs ...string) [][]string {
	var out [][]string
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, []string{pairs[i], pairs[i+1]})
	}
	return out
}

func nRows(n int, label func(i int) string, value func(i int) string) [][]string {
	out := make([][]string, n)
	for i := range out {
		out[i] = []string{label(i), value(i)}
	}
	return out
}

func TestChoosePresentation(t *testing.T) {
	two := []string{"a", "b"}
	city := func(i int) string { return fmt.Sprintf("city%d", i) }
	num := func(i int) string { return fmt.Sprint(i * 10) }
	cases := []struct {
		name         string
		cols         []string
		rows         [][]string
		kind         string
		label, value int
	}{
		{"one number", []string{"n"}, [][]string{{"25"}}, PresentNumber, -1, 0},
		{"one text value", []string{"name"}, [][]string{{"Paris"}}, PresentNumber, -1, 0},
		{"one column many rows", []string{"n"}, [][]string{{"1"}, {"2"}}, PresentTable, -1, -1},
		{"no rows", []string{"n"}, nil, PresentTable, -1, -1},
		{"one row two columns", two, rowsOf("Paris", "3"), PresentTable, -1, -1},
		{"label then value", two, rowsOf("Paris", "3", "Lyon", "5"), PresentBar, 0, 1},
		{"value then label", two, rowsOf("3", "Paris", "5", "Lyon"), PresentBar, 1, 0},
		{"decimals and negatives", two, rowsOf("x", "-1.5", "y", "2e3"), PresentBar, 0, 1},
		{"years ascending", two, rowsOf("2019", "10", "2020", "12", "2021", "9"), PresentLine, 0, 1},
		{"value then years", two, rowsOf("10", "2019", "12", "2020"), PresentLine, 1, 0},
		{"years descending", two, rowsOf("2021", "1", "2020", "2"), PresentLine, 0, 1},
		{"years out of order", two, rowsOf("2020", "1", "2019", "2", "2021", "3"), PresentBar, 0, 1},
		{"months", two, rowsOf("2024-01", "5", "2024-02", "7", "2024-03", "6"), PresentLine, 0, 1},
		{"dates with time", two, rowsOf("2024-01-01T00:00:00Z", "5", "2024-01-02T00:00:00Z", "7"), PresentLine, 0, 1},
		{"ids and values are a bar", two, rowsOf("1", "50", "2", "70"), PresentBar, 0, 1},
		{"duplicate labels", two, rowsOf("Paris", "1", "Paris", "2"), PresentTable, -1, -1},
		{"two text columns", two, rowsOf("Paris", "France", "Lyon", "France"), PresentTable, -1, -1},
		{"null in values", two, rowsOf("Paris", "NULL", "Lyon", "2"), PresentTable, -1, -1},
		{"three columns", []string{"a", "b", "c"}, [][]string{{"x", "1", "2"}, {"y", "3", "4"}}, PresentTable, -1, -1},
		{"30 rows", two, nRows(30, city, num), PresentBar, 0, 1},
		{"31 rows", two, nRows(31, city, num), PresentTable, -1, -1},
		{"not a year", two, rowsOf("123", "1", "124", "2"), PresentBar, 0, 1},
	}
	for _, c := range cases {
		got := ChoosePresentation(c.cols, c.rows)
		if got.Kind != c.kind || got.Label != c.label || got.Value != c.value {
			t.Errorf("%s: got %+v, want %s label=%d value=%d", c.name, got, c.kind, c.label, c.value)
			continue
		}
		if c.label >= 0 && (got.LabelColumn != c.cols[c.label] || got.ValueColumn != c.cols[c.value]) {
			t.Errorf("%s: column names %+v", c.name, got)
		}
	}
}
