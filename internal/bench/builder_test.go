package bench

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mkDB(t *testing.T, root, id string, stmts ...string) {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, id+".sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// A tiny BIRD-shaped dataset: target "shop" (2 tables) and two other
// databases, one with a colliding table name.
func tinyBench(t *testing.T) (BIRD, string) {
	root := t.TempDir()
	dbRoot := filepath.Join(root, "dev_databases")
	mkDB(t, dbRoot, "shop",
		`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`,
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INTEGER REFERENCES users(id), status TEXT, amount REAL)`,
		`INSERT INTO users VALUES (1,'a'),(2,'b'),(3,'c')`,
		`INSERT INTO orders VALUES (1,1,'paid',10),(2,2,'paid',20),(3,3,'open',5),(4,1,'paid',7),(5,2,'open',1),(6,3,'paid',2)`)
	mkDB(t, dbRoot, "crm",
		`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT)`,
		`CREATE TABLE tickets (id INTEGER PRIMARY KEY, user_id INTEGER REFERENCES users(id))`,
		`INSERT INTO users VALUES (1,'x@y')`, `INSERT INTO tickets VALUES (1,1)`)
	mkDB(t, dbRoot, "zoo", `CREATE TABLE animals (id INTEGER PRIMARY KEY, kind TEXT)`, `INSERT INTO animals VALUES (1,'cat')`)

	q := `{"question_id":1,"db_id":"shop","question":"How many paid orders?","evidence":"","SQL":"SELECT COUNT(*) FROM orders WHERE status = 'paid'","difficulty":"simple"}` + "\n"
	qPath := filepath.Join(root, "q.jsonl")
	if err := os.WriteFile(qPath, []byte(q), 0644); err != nil {
		t.Fatal(err)
	}
	return BIRD{QuestionsPath: qPath, DBRoot: dbRoot}, root
}

func build(t *testing.T, ds BIRD, root string, seed int64) *Manifest {
	t.Helper()
	gold, err := ds.Questions()
	if err != nil {
		t.Fatal(err)
	}
	m, err := Build(ds, "shop", Level{Name: "L1", Tables: 7},
		[]TableSource{&DatabaseTables{DS: ds}}, NearDuplicates{}, gold, GoldCache{},
		BuildOptions{OutDir: filepath.Join(root, "out"), ManifestDir: filepath.Join(root, "manifests"),
			Seed: seed, NearDupShare: 0.4, MaxRows: 500, QueryTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBuildPadsRenamesAndKeepsGoldAnswers(t *testing.T) {
	ds, root := tinyBench(t)
	m := build(t, ds, root, 1)

	if m.TotalTables != 7 || m.OriginalTables != 2 {
		t.Fatalf("tables: total %d original %d, want 7 and 2", m.TotalTables, m.OriginalTables)
	}
	if m.NearDuplicates != 2 || m.Unrelated != 3 {
		t.Fatalf("near %d unrelated %d, want 2 and 3", m.NearDuplicates, m.Unrelated)
	}
	if m.EmptyDistractors != 0 {
		t.Fatalf("%d distractors got no rows (foreign-key checks during copy?)", m.EmptyDistractors)
	}
	if m.GoldChecked != 1 || len(m.GoldUnverified) != 0 {
		t.Fatalf("gold checked %d unverified %v", m.GoldChecked, m.GoldUnverified)
	}
	if _, err := os.Stat(filepath.Join(root, "manifests", "L1", "shop.json")); err != nil {
		t.Fatal("manifest not written")
	}

	db, err := sql.Open("sqlite3", "file:"+toSlash(filepath.Join(root, "out", "L1", "shop", "shop.sqlite"))+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// crm.users collides with shop.users: renamed, and crm.tickets must follow it.
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'tickets'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, `REFERENCES "users_crm"`) {
		t.Fatalf("tickets should reference the renamed users_crm:\n%s", ddl)
	}

	// Near-duplicates hold a strict subset of rows (rowid 1 is always left out).
	for _, d := range m.Distractors {
		if d.Kind != KindNearDuplicate {
			continue
		}
		var n, hasFirst int
		_ = db.QueryRow(`SELECT COUNT(*) FROM "` + d.Name + `"`).Scan(&n)
		_ = db.QueryRow(`SELECT COUNT(*) FROM "` + d.Name + `" WHERE id = 1`).Scan(&hasFirst)
		if hasFirst != 0 {
			t.Fatalf("%s should not contain row id 1", d.Name)
		}
	}
}

func TestBuildIsReproducible(t *testing.T) {
	ds, root := tinyBench(t)
	names := func(m *Manifest) string {
		var s []string
		for _, d := range m.Distractors {
			s = append(s, d.Name)
		}
		return strings.Join(s, ",")
	}
	a := names(build(t, ds, root, 7))
	b := names(build(t, ds, root, 7))
	if a != b {
		t.Fatalf("same seed gave different tables:\n%s\n%s", a, b)
	}
}

func TestCreateSQLRoundTrip(t *testing.T) {
	ts := TableSchema{
		Name:    `odd "name"`,
		Columns: []Column{{Name: "a", Type: "INTEGER", PK: 1}, {Name: "b c", Type: "TEXT", NotNull: true}},
		FKs:     []ForeignKey{{From: "a", ToTable: "other"}},
	}
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(createSQL(ts)); err != nil {
		t.Fatalf("%v\n%s", err, createSQL(ts))
	}
	got, err := readSchema(db, "main", ts.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Columns) != 2 || got.Columns[0].PK != 1 || !got.Columns[1].NotNull || len(got.FKs) != 1 {
		t.Fatalf("round trip lost details: %+v", got)
	}
}
