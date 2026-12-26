package db

import (
	"database/sql"
	"io"
	"log/slog"
	"os"
	"testing"

	_ "github.com/lib/pq"
)

// TestExtractPostgres needs a server: set SQLLM_TEST_POSTGRES_URL to an empty
// scratch database's URL. It creates and drops its own tables.
func TestExtractPostgres(t *testing.T) {
	url := os.Getenv("SQLLM_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("SQLLM_TEST_POSTGRES_URL is not set")
	}
	conn, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const drop = `DROP TABLE IF EXISTS "sqllm_t_Child", sqllm_t_other, sqllm_t_parent`
	if _, err := conn.Exec(drop + `;
		CREATE TABLE sqllm_t_parent (a int, b int, PRIMARY KEY (a, b));
		CREATE TABLE "sqllm_t_Child" (x int, y int, note text, PRIMARY KEY (x, y),
			CONSTRAINT same_name FOREIGN KEY (x, y) REFERENCES sqllm_t_parent (a, b));
		CREATE TABLE sqllm_t_other (p int, q int,
			CONSTRAINT same_name FOREIGN KEY (q, p) REFERENCES sqllm_t_parent (a, b))`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.Exec(drop) }()

	tables, err := (&DBExtractor{DB: conn, Driver: "postgres", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).ExtractSchema()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]TableSchema{}
	for _, tb := range tables {
		byName[tb.TableName] = tb
	}
	child, other := byName["sqllm_t_Child"], byName["sqllm_t_other"]
	// x and y are in the primary key and the foreign key, yet listed once.
	if len(child.Columns) != 3 || !child.Columns[0].PrimaryKey || !child.Columns[1].PrimaryKey || child.Columns[2].PrimaryKey {
		t.Fatalf("child columns = %+v", child.Columns)
	}
	want := []ForeignKey{{"sqllm_t_Child", "x", "sqllm_t_parent", "a"}, {"sqllm_t_Child", "y", "sqllm_t_parent", "b"}}
	if len(child.ForeignKeys) != 2 || child.ForeignKeys[0] != want[0] || child.ForeignKeys[1] != want[1] {
		t.Fatalf("child links = %+v", child.ForeignKeys)
	}
	want = []ForeignKey{{"sqllm_t_other", "q", "sqllm_t_parent", "a"}, {"sqllm_t_other", "p", "sqllm_t_parent", "b"}}
	if len(other.ForeignKeys) != 2 || other.ForeignKeys[0] != want[0] || other.ForeignKeys[1] != want[1] {
		t.Fatalf("other links = %+v", other.ForeignKeys)
	}
}
