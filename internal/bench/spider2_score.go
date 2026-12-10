package bench

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// This file reproduces the Spider 2.0-Lite scorer (evaluation_suite/evaluate.py,
// compare_pandas_table and compare_multi_pandas_table) for SQLite tasks.
//
// The official scorer runs the predicted SQL with Python's sqlite3, writes the
// result to CSV with pandas, reads it back with pandas, and compares it column
// by column with each gold CSV (also read with pandas). The round trip decides
// the value types, so it is reproduced here: raw SQLite values become the CSV
// text pandas would write, and both sides are typed the way pandas.read_csv
// types a column.
//
// Matching rules: every gold column (or only the condition_cols ones) must equal
// some predicted column; extra predicted columns are fine. Two columns are equal
// when they have the same length and, after NaN becomes 0 and (with
// ignore_order) both are sorted by str(value), each pair of values is close
// (numbers, abs_tol 0.01) or identical (anything else). With several gold files
// the prediction must match one of them.

// pyVal is one cell as the Python scorer sees it after .values.tolist() and
// normalize(): a number (int, float or bool) or a string. str is Python's str().
type pyVal struct {
	num bool
	f   float64
	s   string
	str string
}

// ScoreSpider2 runs pred on the SQLite file read-only and scores it. predErr
// is the prediction's own failure (it scores 0); err is a failure to score
// at all (bad gold file).
func ScoreSpider2(sqlitePath, pred string, gold Spider2Gold, timeout time.Duration) (ok bool, detail string, predErr, err error) {
	cols, err := spider2PredColumns(sqlitePath, pred, timeout)
	if err != nil {
		return false, "", err, nil
	}
	var golds [][][]pyVal
	for _, p := range gold.Files {
		g, err := readPandasCSV(p)
		if err != nil {
			return false, "", nil, fmt.Errorf("gold %s: %w", p, err)
		}
		golds = append(golds, g)
	}
	rows := 0
	if len(cols) > 0 {
		rows = len(cols[0])
	}
	match, why := spider2Compare(cols, golds, gold)
	if match {
		return true, "", nil, nil
	}
	goldRows := 0
	if len(golds) > 0 && len(golds[0]) > 0 {
		goldRows = len(golds[0][0])
	}
	if why == "" {
		why = "result mismatch"
	}
	return false, fmt.Sprintf("%s (gold %d rows, predicted %d rows x %d columns)", why, goldRows, rows, len(cols)), nil, nil
}

// spider2Compare is compare_multi_pandas_table for several gold files and
// compare_pandas_table for one <id>.csv, with condition_cols applied the way
// each of them reads it.
func spider2Compare(pred [][]pyVal, golds [][][]pyVal, g Spider2Gold) (bool, string) {
	if len(golds) == 0 {
		return false, "no gold"
	}
	if g.Single {
		m, err := compareTable(pred, golds[0], g.ConditionCols, g.IgnoreOrder)
		if err != nil {
			return false, err.Error()
		}
		return m, ""
	}
	conds, err := multiConditionCols(g.ConditionCols, len(golds))
	if err != nil {
		return false, err.Error()
	}
	for i, gold := range golds {
		if i >= len(conds) {
			return false, "condition_cols has fewer entries than gold files"
		}
		m, err := compareTable(pred, gold, conds[i], g.IgnoreOrder)
		if err != nil {
			return false, err.Error()
		}
		if m {
			return true, ""
		}
	}
	return false, ""
}

// multiConditionCols mirrors compare_multi_pandas_table: none/[]/[[]]/[None]
// means every column for every gold; a flat list with several golds applies to
// each; otherwise entry i belongs to gold i.
func multiConditionCols(raw any, n int) ([]any, error) {
	list, isList := raw.([]any)
	empty := raw == nil || (isList && len(list) == 0) ||
		(isList && len(list) == 1 && (list[0] == nil || isEmptyList(list[0])))
	if empty {
		return make([]any, n), nil
	}
	if !isList {
		return nil, fmt.Errorf("condition_cols %v is not a list", raw)
	}
	allLists := true
	for _, x := range list {
		if _, ok := x.([]any); !ok {
			allLists = false
		}
	}
	if n > 1 && !allLists {
		out := make([]any, n)
		for i := range out {
			out[i] = raw
		}
		return out, nil
	}
	return list, nil
}

func isEmptyList(x any) bool {
	l, ok := x.([]any)
	return ok && len(l) == 0
}

// compareTable is compare_pandas_table. cond follows Python truthiness: None,
// 0 and [] mean every gold column; an int is one column; a list of ints is
// those columns.
func compareTable(pred, gold [][]pyVal, cond any, ignoreOrder bool) (bool, error) {
	goldCols := gold
	idx, all, err := conditionIndexes(cond)
	if err != nil {
		return false, err
	}
	if !all {
		goldCols = nil
		for _, i := range idx {
			if i < 0 {
				i += len(gold)
			}
			if i < 0 || i >= len(gold) {
				return false, fmt.Errorf("condition column %d out of range (gold has %d)", i, len(gold))
			}
			goldCols = append(goldCols, gold[i])
		}
	}
	for _, gc := range goldCols {
		found := false
		for _, pc := range pred {
			if vectorsMatch(gc, pc, ignoreOrder) {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

func conditionIndexes(cond any) (idx []int, all bool, err error) {
	switch c := cond.(type) {
	case nil:
		return nil, true, nil
	case float64:
		if c == 0 {
			return nil, true, nil
		}
		return []int{int(c)}, false, nil
	case []any:
		if len(c) == 0 {
			return nil, true, nil
		}
		for _, x := range c {
			f, ok := x.(float64)
			if !ok {
				return nil, false, fmt.Errorf("condition_cols entry %v is not a column number", x)
			}
			idx = append(idx, int(f))
		}
		return idx, false, nil
	}
	return nil, false, fmt.Errorf("condition_cols %v not understood", cond)
}

func vectorsMatch(a, b []pyVal, ignoreOrder bool) bool {
	if len(a) != len(b) {
		return false
	}
	if ignoreOrder {
		a, b = pySorted(a), pySorted(b)
	}
	for i := range a {
		x, y := a[i], b[i]
		switch {
		case x.num && y.num:
			if !isClose(x.f, y.f, 1e-2) {
				return false
			}
		case !x.num && !y.num:
			if x.s != y.s {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// pySorted sorts like sorted(v, key=lambda x: (x is None, str(x), isinstance(x, (int, float)))).
func pySorted(v []pyVal) []pyVal {
	out := append([]pyVal(nil), v...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].str != out[j].str {
			return pyStrLess(out[i].str, out[j].str)
		}
		return !out[i].num && out[j].num
	})
	return out
}

// pyStrLess compares by Unicode code point, as Python compares str.
func pyStrLess(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	for i := 0; i < len(ra) && i < len(rb); i++ {
		if ra[i] != rb[i] {
			return ra[i] < rb[i]
		}
	}
	return len(ra) < len(rb)
}

// isClose is math.isclose(a, b, abs_tol=tol) with the default rel_tol 1e-9.
func isClose(a, b, tol float64) bool {
	if a == b {
		return true
	}
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return false
	}
	d := math.Abs(a - b)
	return d <= math.Max(1e-9*math.Max(math.Abs(a), math.Abs(b)), tol)
}

// ---------- the prediction: SQLite → pandas CSV text ----------

// spider2PredColumns runs the query and returns its columns as the official
// scorer sees them after writing and re-reading the CSV.
func spider2PredColumns(sqlitePath, query string, timeout time.Duration) ([][]pyVal, error) {
	conn, err := sqlite3.OpenFlags(sqlitePath, sqlite3.OPEN_READONLY)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn.SetInterrupt(ctx)

	stmt, _, err := conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, errors.New("empty query")
	}
	defer stmt.Close()
	n := stmt.ColumnCount()
	raw := make([][]any, n)
	for stmt.Step() {
		for i := 0; i < n; i++ {
			var v any
			switch stmt.ColumnType(i) {
			case sqlite3.INTEGER:
				v = stmt.ColumnInt64(i)
			case sqlite3.FLOAT:
				v = stmt.ColumnFloat(i)
			case sqlite3.TEXT:
				v = stmt.ColumnText(i)
			case sqlite3.BLOB:
				v = stmt.ColumnBlob(i, nil)
			default:
				v = nil
			}
			raw[i] = append(raw[i], v)
		}
	}
	if err := stmt.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("query timed out after %s", timeout)
		}
		return nil, err
	}
	cols := make([][]pyVal, n)
	for i, col := range raw {
		cols[i] = inferPandasColumn(pandasCSVCells(col))
	}
	return cols, nil
}

// pandasCSVCells is the CSV text pandas writes for one column of
// read_sql_query's DataFrame: an all-integer column as integers; integers
// with NULLs or floats as float64 (repr, NULL empty); anything with text as
// objects (str(value), None empty).
func pandasCSVCells(col []any) []string {
	allInt, numeric := true, true
	for _, v := range col {
		switch v.(type) {
		case int64:
		case nil:
			allInt = false
		case float64:
			allInt = false
		default:
			allInt, numeric = false, false
		}
	}
	out := make([]string, len(col))
	for i, v := range col {
		switch x := v.(type) {
		case nil:
			out[i] = ""
		case int64:
			if allInt || !numeric {
				out[i] = strconv.FormatInt(x, 10)
			} else {
				out[i] = pyFloatRepr(float64(x))
			}
		case float64:
			if math.IsNaN(x) {
				out[i] = ""
			} else {
				out[i] = pyFloatRepr(x)
			}
		case string:
			out[i] = x
		case []byte:
			out[i] = pyBytesRepr(x)
		}
	}
	return out
}

// ---------- pandas.read_csv typing ----------

// pandasNA is pandas.read_csv's default na_values (plus the empty cell).
var pandasNA = map[string]bool{
	"": true, "#N/A": true, "#N/A N/A": true, "#NA": true, "-1.#IND": true, "-1.#QNAN": true,
	"-NaN": true, "-nan": true, "1.#IND": true, "1.#QNAN": true, "<NA>": true, "N/A": true,
	"NA": true, "NULL": true, "NaN": true, "None": true, "n/a": true, "nan": true, "null": true,
}

var pandasTrue = map[string]bool{"True": true, "TRUE": true, "true": true}
var pandasFalse = map[string]bool{"False": true, "FALSE": true, "false": true}

// inferPandasColumn types one column of CSV text the way read_csv does
// (integers, else floats, else booleans, else strings; NA cells make an integer
// column float) and applies normalize(): NaN becomes the integer 0.
func inferPandasColumn(cells []string) []pyVal {
	zero := pyVal{num: true, f: 0, str: "0"}
	out := make([]pyVal, len(cells))
	hasNA, allInt, allFloat, allBool, seen := false, true, true, true, false
	ints := make([]int64, len(cells))
	floats := make([]float64, len(cells))
	for i, c := range cells {
		if pandasNA[c] {
			hasNA = true
			continue
		}
		seen = true
		if n, err := strconv.ParseInt(c, 10, 64); err == nil {
			ints[i], floats[i] = n, float64(n)
		} else {
			allInt = false
			if f, ok := pandasFloat(c); ok {
				floats[i] = f
			} else {
				allFloat = false
			}
		}
		if !pandasTrue[c] && !pandasFalse[c] {
			allBool = false
		}
	}
	for i, c := range cells {
		switch {
		case pandasNA[c]:
			out[i] = zero
		case !seen:
			out[i] = zero
		case allInt && !hasNA:
			out[i] = pyVal{num: true, f: float64(ints[i]), str: strconv.FormatInt(ints[i], 10)}
		case allInt || allFloat:
			out[i] = pyVal{num: true, f: floats[i], str: pyFloatRepr(floats[i])}
		case allBool:
			if pandasTrue[c] {
				out[i] = pyVal{num: true, f: 1, str: "True"}
			} else {
				out[i] = pyVal{num: true, f: 0, str: "False"}
			}
		default:
			out[i] = pyVal{s: c, str: c}
		}
	}
	return out
}

// pandasFloat parses a float the way read_csv accepts one: decimal or
// exponent notation, inf/infinity; no hex, no underscores.
func pandasFloat(s string) (float64, bool) {
	if s == "" || strings.ContainsAny(s, "_xXpP") && !isInfWord(s) {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func isInfWord(s string) bool {
	t := strings.ToLower(strings.TrimLeft(s, "+-"))
	return t == "inf" || t == "infinity"
}

// readPandasCSV reads a CSV the way pandas.read_csv does (header row, typed
// columns) and returns its columns.
func readPandasCSV(path string) ([][]pyVal, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		if err == io.EOF {
			return nil, errors.New("no columns to parse from file")
		}
		return nil, err
	}
	cols := make([][]string, len(header))
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(rec) > len(header) {
			return nil, fmt.Errorf("row with %d fields, header has %d", len(rec), len(header))
		}
		for i := range header {
			v := ""
			if i < len(rec) {
				v = rec[i]
			}
			cols[i] = append(cols[i], v)
		}
	}
	out := make([][]pyVal, len(cols))
	for i, c := range cols {
		out[i] = inferPandasColumn(c)
	}
	return out, nil
}

// ---------- Python reprs ----------

// pyFloatRepr is Python's repr(float): shortest round-trip digits, fixed
// notation for exponents -4..15 (always with a fraction), else 1.5e+16.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // -d.ddde±XX
	mant, expStr, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expStr)
	if exp >= -4 && exp < 16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	sign := "+"
	if exp < 0 {
		sign, exp = "-", -exp
	}
	return fmt.Sprintf("%se%s%02d", mant, sign, exp)
}

// pyBytesRepr is str(bytes) in Python: b'...' with escapes.
func pyBytesRepr(b []byte) string {
	var sb strings.Builder
	sb.WriteString("b'")
	for _, c := range b {
		switch {
		case c == '\\':
			sb.WriteString(`\\`)
		case c == '\'':
			sb.WriteString(`\'`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c == '\t':
			sb.WriteString(`\t`)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&sb, `\x%02x`, c)
		default:
			sb.WriteByte(c)
		}
	}
	sb.WriteString("'")
	return sb.String()
}
