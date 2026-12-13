package bench

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPythonJSONToStrict(t *testing.T) {
	got := string(pythonJSONToStrict([]byte(`{"a": NaN, "b": "NaN", "c": [-Infinity, Infinity], "d": "x\"NaN"}`)))
	if got != `{"a": null, "b": "NaN", "c": [null, null], "d": "x\"NaN"}` {
		t.Errorf("got %s", got)
	}
}

func TestSnowIDs(t *testing.T) {
	for _, inst := range []string{"sf001", "sf_bq011", "sf_ga001", "sf_local004", "sf_bq425"} {
		id, ok := SnowQuestionID(inst)
		if !ok {
			t.Fatalf("%s not parsed", inst)
		}
		if back := SnowInstanceID(strconv.Itoa(id)); back != inst {
			t.Errorf("%s → %d → %s", inst, id, back)
		}
	}
	if _, ok := SnowQuestionID("bq011"); ok {
		t.Error("bq011 parsed")
	}
}

// A two-schema fake database: one table with JSON metadata and sample rows,
// one known only from its DDL.
func writeFakeSnow(t *testing.T) Spider2Snow {
	t.Helper()
	root := t.TempDir()
	meta := filepath.Join(root, "resource", "databases", "SHOP")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(meta, "SALES"), 0755))
	must(os.MkdirAll(filepath.Join(meta, "LOGS"), 0755))
	must(os.WriteFile(filepath.Join(meta, "SALES", "DDL.csv"), []byte("table_name,description,DDL\n"+
		"ORDERS,,\"create or replace TABLE ORDERS (\n\t\"\"id\"\" NUMBER(38,0),\n\t\"\"total\"\" FLOAT\n);\"\n"), 0644))
	must(os.WriteFile(filepath.Join(meta, "SALES", "ORDERS.json"), []byte(`{"table_name":"SALES.ORDERS",
		"column_names":["id","total","note"],"column_types":["NUMBER","FLOAT","VARIANT"],
		"description":["Order id","Order total",""],
		"sample_rows":[{"id":1,"total":9.5,"note":{"a":1}},{"id":2,"total":3,"note":null}]}`), 0644))
	must(os.WriteFile(filepath.Join(meta, "LOGS", "DDL.csv"), []byte("table_name,description,DDL\n"+
		"EVENTS_20240101,,\"create or replace TABLE EVENTS_20240101 (\n\t\"\"event\"\" VARCHAR(16777216),\n\t\"\"ts\"\" TIMESTAMP_NTZ(9)\n);\"\n"), 0644))
	return Spider2Snow{Root: root, DBRoot: filepath.Join(root, "built")}
}

func TestBuildSnowSampleAndTablesRead(t *testing.T) {
	s := writeFakeSnow(t)
	n, err := s.BuildSnowSample("SHOP")
	if err != nil || n != 2 {
		t.Fatalf("built %d tables, err %v", n, err)
	}
	if n, _ := s.BuildSnowSample("SHOP"); n != -1 {
		t.Error("an existing sample should be kept")
	}
	path, err := s.DatabasePath("SHOP")
	if err != nil {
		t.Fatal(err)
	}
	// JSON columns win over the DDL ("note" exists only in the JSON).
	tables, fromText, err := SnowTablesRead(path, `SELECT o.note FROM "SALES.ORDERS" o JOIN "LOGS.EVENTS_20240101" e ON 1=1`)
	if err != nil || fromText || strings.Join(tables, ",") != "logs.events_20240101,sales.orders" {
		t.Fatalf("tables %v fromText %v err %v", tables, fromText, err)
	}
	// A query that does not prepare here falls back to names in the text.
	tables, fromText, _ = SnowTablesRead(path, `SELECT QUALIFY x FROM SALES.ORDERS`)
	if !fromText || strings.Join(tables, ",") != "sales.orders" {
		t.Fatalf("fallback: %v %v", tables, fromText)
	}
	// "sales.orders" inside a longer name does not count.
	if containsName(`select * from sales.orders_2`, "sales.orders") {
		t.Error("prefix matched")
	}
	descs, _ := s.ColumnDescriptions("SHOP", "SALES.ORDERS")
	if descs["total"].Description != "Order total" || len(descs) != 2 {
		t.Errorf("descriptions %v", descs)
	}
}

// With the real data (SQLLM_SNOW_ROOT = spider2-snow folder, SQLLM_SNOW_DB =
// where samples are built, SQLLM_SNOW_IDS = instance ids): every gold table of
// those tasks exists in its sample copy, so full recall is possible.
func TestSnowGoldTablesExist(t *testing.T) {
	root, dbRoot, ids := os.Getenv("SQLLM_SNOW_ROOT"), os.Getenv("SQLLM_SNOW_DB"), os.Getenv("SQLLM_SNOW_IDS")
	if root == "" || dbRoot == "" || ids == "" {
		t.Skip("set SQLLM_SNOW_ROOT, SQLLM_SNOW_DB and SQLLM_SNOW_IDS to run")
	}
	s := Spider2Snow{Root: root, DBRoot: dbRoot, GoldTablesPath: filepath.Join(root, "..", "methods", "gold-tables", "spider2-snow-gold-tables.jsonl")}
	qs, err := s.Questions()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range qs {
		inst := SnowInstanceID(q.ID)
		if !strings.Contains(","+ids+",", ","+inst+",") {
			continue
		}
		n, err := s.BuildSnowSample(q.DBID)
		if err != nil {
			t.Fatalf("%s: %v", q.DBID, err)
		}
		if n >= 0 {
			t.Logf("built %s: %d tables", q.DBID, n)
		}
		local, other, err := s.GoldTables(q)
		if err != nil {
			t.Fatal(err)
		}
		path, _ := s.DatabasePath(q.DBID)
		var quoted []string
		for _, g := range local {
			quoted = append(quoted, `SELECT 1 FROM "`+g+`"`)
		}
		got, fromText, err := SnowTablesRead(path, strings.Join(quoted, " UNION ALL "))
		if err != nil || fromText {
			t.Errorf("%s: gold tables do not all exist in the sample (%v, fromText %v)", inst, err, fromText)
			continue
		}
		if len(got) != len(local) {
			t.Errorf("%s: %d of %d gold tables found", inst, len(got), len(local))
		}
		t.Logf("%s %s: %d gold tables present, %d in other databases", inst, q.DBID, len(local), len(other))
	}
}
