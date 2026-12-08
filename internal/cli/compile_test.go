package cli

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
)

func TestCompileCommandFromMetadataFile(t *testing.T) {
	dir := t.TempDir()
	metaPath := filepath.Join(dir, "shop-1234abcd.meta.db")
	conn, err := sql.Open("sqlite3", metaPath)
	if err != nil {
		t.Fatal(err)
	}
	store := db.NewSQLiteStore(conn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := store.InitSchema(); err != nil {
		t.Fatal(err)
	}
	err = store.SaveTables([]db.TableSchema{
		{TableName: "customers", Columns: []db.ColumnData{{Name: "id", Type: "INTEGER", PrimaryKey: true}}},
		{TableName: "orders", Columns: []db.ColumnData{{Name: "id", Type: "INTEGER", PrimaryKey: true}, {Name: "customer_id", Type: "INTEGER"}},
			ForeignKeys: []db.ForeignKey{{FromTable: "orders", FromColumn: "customer_id", ToTable: "customers", ToColumn: "id"}}},
		{TableName: "notes", Columns: []db.ColumnData{{Name: "body", Type: "TEXT"}}},
	})
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "folder")
	f := compileFlags{metadata: metaPath, out: out, batch: true}
	var buf bytes.Buffer
	if err := runCompile(context.Background(), &buf, f); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Database shop-1234abcd: 3 tables, 2 areas (1 multi-table, 1 single-table)", "Files: 8 written, 0 unchanged"} {
		if !strings.Contains(buf.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, buf.String())
		}
	}
	page := filepath.Join(out, "customers", "orders.md")
	if _, err := os.Stat(page); err != nil {
		t.Fatal(err)
	}
	// A person adds notes; the second compile writes nothing and keeps them.
	data, _ := os.ReadFile(page)
	edited := strings.Replace(string(data), "<!-- Add notes here; sqllm compile keeps this section as written. -->", "Orders are final.", 1)
	if err := os.WriteFile(page, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(out, ".sqllm-folder.json")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(manifest, old, old); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := runCompile(context.Background(), &buf, f); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(manifest); !st.ModTime().Equal(old) {
		t.Error("manifest rewritten on an unchanged compile")
	}
	if !strings.Contains(buf.String(), "Files: 0 written, 8 unchanged") {
		t.Errorf("second compile wrote files:\n%s", buf.String())
	}
	if got, _ := os.ReadFile(page); string(got) != edited {
		t.Error("notes changed")
	}

	buf.Reset()
	f.dryRun = true
	if err := runCompile(context.Background(), &buf, f); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "LLM pass: 2 requests (batch, half price)") || !strings.Contains(buf.String(), "Dry run: nothing written") {
		t.Errorf("dry run output:\n%s", buf.String())
	}
}
