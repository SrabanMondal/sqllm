package bench

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// Column names, row order and duplicates must not matter (BIRD's set
// comparison); different values must. NULL and blobs render as text.
func TestRowSetMatchesBirdSemantics(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		"CREATE TABLE t (id INTEGER, name TEXT, b BLOB)",
		"INSERT INTO t VALUES (1,'x',NULL),(2,'y',x'6869'),(2,'y',x'6869')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}

	gold, err := RowSet(db, "SELECT id, name FROM t ORDER BY id", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	same, err := RowSet(db, "SELECT DISTINCT id AS a, name AS b FROM t ORDER BY id DESC", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !SameRowSet(gold, same) {
		t.Fatal("aliases, order and duplicates should not change the result set")
	}
	diff, err := RowSet(db, "SELECT id, name FROM t WHERE id = 1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if SameRowSet(gold, diff) {
		t.Fatal("different rows must not match")
	}

	vals, err := RowSet(db, "SELECT id, b FROM t", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"1\x1fNULL", "2\x1fhi"} {
		if _, ok := vals[k]; !ok {
			t.Errorf("missing row %q in %v", k, vals)
		}
	}
}

func TestFormatValue(t *testing.T) {
	tm := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		in   any
		want string
	}{
		{nil, "NULL"},
		{[]byte("ab"), "ab"},
		{tm, "2024-01-02T03:04:05Z"},
		{int64(3), "3"},
		{1.5, "1.5"},
		{"s", "s"},
	}
	for _, c := range cases {
		if got := formatValue(c.in); got != c.want {
			t.Errorf("formatValue(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}
