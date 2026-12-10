package bench

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPyFloatRepr(t *testing.T) {
	for f, want := range map[float64]string{
		3: "3.0", 0.1: "0.1", 0.30000000000000004: "0.30000000000000004", -0.5: "-0.5",
		1e16: "1e+16", 1.5e16: "1.5e+16", 1e-5: "1e-05", 0.0001: "0.0001", 123456789012345.6: "123456789012345.6",
		1e15: "1000000000000000.0",
	} {
		if got := pyFloatRepr(f); got != want {
			t.Errorf("pyFloatRepr(%v) = %q, want %q", f, got, want)
		}
	}
}

func vals(c []pyVal) []string {
	out := make([]string, len(c))
	for i, v := range c {
		out[i] = v.str
		if !v.num {
			out[i] = "'" + v.s + "'"
		}
	}
	return out
}

// read_csv typing: ints, ints with NA (float), floats, strings with NA, NA
// tokens such as "None", all-NA.
func TestInferPandasColumn(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{[]string{"1", "2", "10"}, "1 2 10"},
		{[]string{"1", "", "3"}, "1.0 0 3.0"},
		{[]string{"1.5", "2"}, "1.5 2.0"},
		{[]string{"a", "None", "b"}, "'a' 0 'b'"},
		{[]string{"", "NA"}, "0 0"},
		{[]string{"True", "False"}, "True False"},
		{[]string{"007", "x"}, "'007' 'x'"},
	} {
		if got := strings.Join(vals(inferPandasColumn(tc.in)), " "); got != tc.want {
			t.Errorf("%q: got %s, want %s", tc.in, got, tc.want)
		}
	}
}

// The pandas round trip of a SQLite result: an integer column with a NULL
// turns float, text stays text, NULL text becomes 0.
func TestPandasCSVCells(t *testing.T) {
	got := pandasCSVCells([]any{int64(1), nil, int64(3)})
	if strings.Join(got, ",") != "1.0,,3.0" {
		t.Errorf("int+NULL: %q", got)
	}
	got = pandasCSVCells([]any{int64(1), "x", 2.5})
	if strings.Join(got, ",") != "1,x,2.5" {
		t.Errorf("mixed: %q", got)
	}
}

func col(cells ...string) []pyVal { return inferPandasColumn(cells) }

func TestCompareTable(t *testing.T) {
	gold := [][]pyVal{col("a", "b"), col("1", "2")}
	// Extra predicted columns and a different column order are fine; values
	// within 0.01 match; order is ignored only when asked.
	pred := [][]pyVal{col("2.004", "1"), col("x", "y"), col("b", "a")}
	if ok, _ := compareTable(pred, gold, nil, true); !ok {
		t.Error("ignore_order match failed")
	}
	if ok, _ := compareTable(pred, gold, nil, false); ok {
		t.Error("order should matter without ignore_order")
	}
	// condition_cols [1]: only the numbers must match.
	if ok, _ := compareTable([][]pyVal{col("1", "2")}, gold, []any{1.0}, false); !ok {
		t.Error("condition_cols [1]")
	}
	// A wrong value fails; a number never equals its text.
	if ok, _ := compareTable([][]pyVal{col("1", "2.5")}, gold, []any{1.0}, false); ok {
		t.Error("2.5 vs 2 matched")
	}
	if ok, _ := compareTable([][]pyVal{col("1", "x")}, [][]pyVal{col("1", "0")}, nil, false); ok {
		t.Error("text matched a number")
	}
	// NULL is 0.
	if ok, _ := compareTable([][]pyVal{col("", "5")}, [][]pyVal{col("0", "5")}, nil, false); !ok {
		t.Error("NULL should equal 0")
	}
}

// compare_multi_pandas_table's reading of condition_cols.
func TestMultiConditionCols(t *testing.T) {
	var nested, flat any
	_ = json.Unmarshal([]byte(`[[1],[0]]`), &nested)
	_ = json.Unmarshal([]byte(`[0,1]`), &flat)
	if c, _ := multiConditionCols(nested, 2); len(c) != 2 || c[0].([]any)[0].(float64) != 1 {
		t.Errorf("nested: %v", c)
	}
	if c, _ := multiConditionCols(flat, 2); len(c) != 2 || len(c[1].([]any)) != 2 {
		t.Errorf("flat with 2 golds: %v", c)
	}
	// One _a file with a flat list: entry 0 is the int 0, which is falsy, so
	// every column counts (a quirk of the official code, kept).
	c, _ := multiConditionCols(flat, 1)
	if idx, all, _ := conditionIndexes(c[0]); !all || idx != nil {
		t.Errorf("flat with 1 gold: %v", c)
	}
}

// spider2GoldSQLMismatch are tasks whose shipped gold SQL does not produce
// their gold result files (checked by hand, 2026-12-10): local003 fails to run
// (a double-quoted string), and the others return other columns or values than
// the gold CSVs hold (local023 lacks a third column; local029, local066 differ
// in columns or counts; local210, local219 lack the numeric condition column).
// The official scorer fails them the same way. local131 and local309 were not
// inspected.
var spider2GoldSQLMismatch = map[string]bool{
	"local003": true, "local023": true, "local029": true, "local066": true,
	"local131": true, "local210": true, "local219": true, "local309": true,
}

// With the real Spider 2.0-Lite data (SQLLM_SPIDER2_ROOT = spider2-lite folder,
// SQLLM_SPIDER2_DB = the <db>/<db>.sqlite folder): every shipped gold SQL
// outside the known mismatches scores 1 against its own gold result, and a
// query that returns nothing scores 0.
func TestSpider2GoldSQLScores(t *testing.T) {
	root, dbRoot := os.Getenv("SQLLM_SPIDER2_ROOT"), os.Getenv("SQLLM_SPIDER2_DB")
	if root == "" || dbRoot == "" {
		t.Skip("set SQLLM_SPIDER2_ROOT and SQLLM_SPIDER2_DB to run")
	}
	ds := Spider2Lite{Root: root, DBRoot: dbRoot}
	qs, err := ds.Questions()
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 135 {
		t.Errorf("%d local tasks, want 135", len(qs))
	}
	withSQL, pass := 0, 0
	for _, q := range qs {
		g, err := ds.Gold(q.ID)
		if err != nil {
			t.Errorf("%s: %v", Spider2InstanceID(q.ID), err)
			continue
		}
		if q.GoldSQL == "" {
			continue
		}
		withSQL++
		path, err := ds.DatabasePath(q.DBID)
		if err != nil {
			t.Fatal(err)
		}
		inst := Spider2InstanceID(q.ID)
		ok, detail, predErr, err := ScoreSpider2(path, q.GoldSQL, g, 120*time.Second)
		switch {
		case err != nil:
			t.Errorf("%s: scoring: %v", inst, err)
		case ok && spider2GoldSQLMismatch[inst]:
			t.Logf("%s: listed as a mismatch but scores 1 now", inst)
			pass++
		case ok:
			pass++
		case spider2GoldSQLMismatch[inst]:
			// known data problem
		case predErr != nil:
			t.Errorf("%s: gold SQL fails: %v", inst, predErr)
		default:
			t.Errorf("%s: gold SQL does not match its gold result: %s", inst, detail)
		}
		if ok, _, _, _ := ScoreSpider2(path, "SELECT 1 WHERE 0", g, 10*time.Second); ok {
			t.Errorf("%s: an empty result scored 1", Spider2InstanceID(q.ID))
		}
	}
	t.Logf("gold SQL scored 1 on %d of %d tasks that ship one", pass, withSQL)
	if withSQL == 0 {
		t.Error("no task ships gold SQL")
	}
}
