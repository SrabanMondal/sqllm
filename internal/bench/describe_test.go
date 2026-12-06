package bench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestBIRDColumnDescriptions(t *testing.T) {
	root := t.TempDir()
	descRoot := filepath.Join(root, "orig")
	bom := "\xEF\xBB\xBF"
	writeFile(t, filepath.Join(descRoot, "shop", "database_description", "Orders.CSV"),
		bom+"original_column_name,column_name,column_description,data_format,value_description\n"+
			bom+"id,,order id,integer,\n"+
			"Status , order status,\"state of the order, as text\",text,\"paid = settled; open = waiting\"\n"+
			",ignored,no name,,\n")

	ds := BIRD{DBRoot: filepath.Join(root, "padded"), DescRoot: descRoot}
	got, err := ds.ColumnDescriptions("shop", "orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d columns, want 2: %v", len(got), got)
	}
	if d := got["id"]; d.Original != "id" || d.Description != "order id" {
		t.Errorf("BOM not stripped or fields wrong: %+v", d)
	}
	st, ok := got["status"]
	if !ok {
		t.Fatalf("status missing (keys should be lower-cased): %v", got)
	}
	if st.Expanded != "order status" || st.Values != "paid = settled; open = waiting" {
		t.Errorf("status = %+v", st)
	}
	if h := st.Hint(); h != "order status; state of the order, as text; values: paid = settled; open = waiting" {
		t.Errorf("hint = %q", h)
	}
	if h := got["id"].Hint(); h != "order id" {
		t.Errorf("id hint = %q", h)
	}

	// No description file for this table, and no folder for this database.
	if m, err := ds.ColumnDescriptions("shop", "users"); err != nil || len(m) != 0 {
		t.Errorf("missing file: %v, %v", m, err)
	}
	if m, err := ds.ColumnDescriptions("zoo", "animals"); err != nil || len(m) != 0 {
		t.Errorf("missing folder: %v, %v", m, err)
	}

	// Without DescRoot the descriptions are read from DBRoot.
	if m, _ := (BIRD{DBRoot: descRoot}).ColumnDescriptions("shop", "orders"); len(m) != 2 {
		t.Errorf("DescRoot fallback: got %d columns", len(m))
	}
	var _ Describer = ds
}

func TestColumnDescHintTruncates(t *testing.T) {
	d := ColumnDesc{Original: "c", Description: strings.Repeat("word ", 100)}
	if h := d.Hint(); len([]rune(h)) != 243 || !strings.HasSuffix(h, "...") {
		t.Errorf("hint length %d: %q", len([]rune(h)), h)
	}
	if h := (ColumnDesc{Original: "Name", Expanded: "name", Description: "NAME"}).Hint(); h != "" {
		t.Errorf("hint repeating the name should be empty, got %q", h)
	}
}

func TestBIRDQuestionsFormats(t *testing.T) {
	dir := t.TempDir()
	line := `{"question_id":5,"db_id":"shop","question":"q?","evidence":"e","SQL":"SELECT 1","difficulty":"simple"}`
	jsonl := filepath.Join(dir, "q.jsonl")
	writeFile(t, jsonl, "\n"+line+"\n\n")
	arr := filepath.Join(dir, "q.json")
	writeFile(t, arr, "["+line+"]")
	for _, p := range []string{jsonl, arr} {
		qs, err := BIRD{QuestionsPath: p}.Questions()
		if err != nil {
			t.Fatal(err)
		}
		want := Question{ID: "5", DBID: "shop", Text: "q?", Evidence: "e", GoldSQL: "SELECT 1", Difficulty: "simple"}
		if len(qs) != 1 || qs[0] != want {
			t.Errorf("%s: got %+v", p, qs)
		}
	}

	bad := filepath.Join(dir, "bad.jsonl")
	writeFile(t, bad, `{"question_id":1,"db_id":"shop","question":"q?"}`)
	if _, err := (BIRD{QuestionsPath: bad}).Questions(); err == nil {
		t.Error("a question without SQL should be rejected")
	}
}
