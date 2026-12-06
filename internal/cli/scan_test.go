package cli

import (
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
)

type scanEnv struct {
	homeDir      string
	targetDBPath string
	storeDBPath  string
	targetDB     *sql.DB
}

type tableSnapshot struct {
	Hash        string
	Columns     []string
	ForeignKeys []string
}

type diffCounts struct {
	Unchanged int
	Updated   int
	New       int
	Deleted   int
}

func TestScanPipelineIncrementalIntegration(t *testing.T) {
	env := newScanEnv(t)
	createInitialSchema(t, env.targetDB)

	previous := map[string]tableSnapshot{}

	// 1) Initial Scan
	logPhaseTimings(t, env.targetDB)
	savingStart := time.Now()
	runScanCommand(t)
	t.Logf("timing saving=%s", time.Since(savingStart))

	current := loadStoreSnapshot(t, env.storeDBPath)
	diff := diffSnapshots(previous, current)
	if diff.New != 3 || diff.Updated != 0 || diff.Deleted != 0 {
		t.Fatalf("initial scan diff mismatch: got new=%d updated=%d deleted=%d", diff.New, diff.Updated, diff.Deleted)
	}
	if len(current) != 3 {
		t.Fatalf("initial scan expected 3 tables in store, got %d", len(current))
	}
	for name, snap := range current {
		if snap.Hash == "" {
			t.Fatalf("expected non-empty hash for table %q", name)
		}
	}
	previous = current

	// 2) No Changes Scan
	logPhaseTimings(t, env.targetDB)
	savingStart = time.Now()
	runScanCommand(t)
	t.Logf("timing saving=%s", time.Since(savingStart))

	current = loadStoreSnapshot(t, env.storeDBPath)
	diff = diffSnapshots(previous, current)
	if diff.New != 0 || diff.Updated != 0 || diff.Deleted != 0 {
		t.Fatalf("no-changes scan diff mismatch: got new=%d updated=%d deleted=%d", diff.New, diff.Updated, diff.Deleted)
	}
	if diff.Unchanged != 3 {
		t.Fatalf("no-changes scan expected unchanged=3, got %d", diff.Unchanged)
	}
	previous = current

	// 3) Schema Update (orders table changed)
	modifyOrdersSchema(t, env.targetDB)

	logPhaseTimings(t, env.targetDB)
	savingStart = time.Now()
	runScanCommand(t)
	t.Logf("timing saving=%s", time.Since(savingStart))

	current = loadStoreSnapshot(t, env.storeDBPath)
	diff = diffSnapshots(previous, current)
	if diff.Updated != 1 || diff.New != 0 || diff.Deleted != 0 {
		t.Fatalf("schema-update scan diff mismatch: got new=%d updated=%d deleted=%d", diff.New, diff.Updated, diff.Deleted)
	}

	ordersSnap, ok := current["orders"]
	if !ok {
		t.Fatalf("expected orders table in store after update")
	}
	if !contains(ordersSnap.Columns, "amount") || !contains(ordersSnap.Columns, "status") {
		t.Fatalf("expected updated orders columns to include amount and status; got %v", ordersSnap.Columns)
	}
	if contains(ordersSnap.Columns, "total") {
		t.Fatalf("expected old column total to be removed from orders; got %v", ordersSnap.Columns)
	}

	orderRelCount := countRelationshipsFromTable(t, env.storeDBPath, "orders")
	if orderRelCount != 2 {
		t.Fatalf("expected exactly 2 relationships from orders after update, got %d", orderRelCount)
	}
	previous = current

	// 4) New Table Added
	addPaymentsTable(t, env.targetDB)

	logPhaseTimings(t, env.targetDB)
	savingStart = time.Now()
	runScanCommand(t)
	t.Logf("timing saving=%s", time.Since(savingStart))

	current = loadStoreSnapshot(t, env.storeDBPath)
	diff = diffSnapshots(previous, current)
	if diff.New != 1 || diff.Updated != 0 || diff.Deleted != 0 {
		t.Fatalf("new-table scan diff mismatch: got new=%d updated=%d deleted=%d", diff.New, diff.Updated, diff.Deleted)
	}
	if _, ok := current["payments"]; !ok {
		t.Fatalf("expected payments table to be stored after scan")
	}
	previous = current

	// 5) Table Deleted
	deletedTableID := getTableIDByName(t, env.storeDBPath, "products")
	dropProductsTable(t, env.targetDB)

	logPhaseTimings(t, env.targetDB)
	savingStart = time.Now()
	runScanCommand(t)
	t.Logf("timing saving=%s", time.Since(savingStart))

	current = loadStoreSnapshot(t, env.storeDBPath)
	diff = diffSnapshots(previous, current)
	if diff.Deleted != 1 || diff.New != 0 || diff.Updated != 0 {
		t.Fatalf("delete-table scan diff mismatch: got new=%d updated=%d deleted=%d", diff.New, diff.Updated, diff.Deleted)
	}

	for _, tc := range []struct {
		tableName string
		exists    bool
	}{
		{tableName: "users", exists: true},
		{tableName: "orders", exists: true},
		{tableName: "payments", exists: true},
		{tableName: "products", exists: false},
	} {
		_, exists := current[tc.tableName]
		if exists != tc.exists {
			t.Fatalf("table existence mismatch for %q: got %t want %t", tc.tableName, exists, tc.exists)
		}
	}

	if countColumnsByTableID(t, env.storeDBPath, deletedTableID) != 0 {
		t.Fatalf("expected deleted table columns to be removed for table_id=%d", deletedTableID)
	}
	if countRelationshipsByTableName(t, env.storeDBPath, "products") != 0 {
		t.Fatalf("expected relationships for deleted table products to be removed")
	}
}

// scan profiles tables; --privacy overrides the profile, and a changed mode
// re-profiles tables whose schema did not change.
func TestScanProfilesColumnsAndPrivacyFlag(t *testing.T) {
	env := newScanEnv(t)
	createInitialSchema(t, env.targetDB)
	applySQL(t, env.targetDB,
		`INSERT INTO users (id, name, email) VALUES (1, 'Ann', 'ann@x.org'), (2, 'Bob', ''), (3, 'Cy', NULL)`)

	userProfiles := func() map[string]*db.ColumnProfile {
		t.Helper()
		storeDB, err := sql.Open("sqlite3", env.storeDBPath)
		if err != nil {
			t.Fatal(err)
		}
		defer storeDB.Close()
		tbl, err := db.NewSQLiteStore(storeDB, silentLogger()).GetTableByName("users")
		if err != nil || tbl == nil {
			t.Fatalf("users: %v", err)
		}
		out := map[string]*db.ColumnProfile{}
		for _, c := range tbl.Columns {
			out[c.Name] = c.Profile
		}
		return out
	}

	runScanCommand(t)
	p := userProfiles()
	if p["name"] == nil || p["name"].Privacy != db.PrivacySamples || len(p["name"].TopValues) != 3 || p["name"].TableRows != 3 {
		t.Fatalf("name profile = %+v", p["name"])
	}
	if e := p["email"]; e == nil || !e.Masked || e.EmptyFraction == 0 || e.NullFraction == 0 {
		t.Errorf("email profile = %+v", e)
	}

	cmd := newScanCommand()
	if err := cmd.Flags().Set("privacy", "shape"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatal(err)
	}
	p = userProfiles()
	if p["name"] == nil || p["name"].Privacy != db.PrivacyShape || len(p["name"].TopValues) != 0 {
		t.Errorf("after --privacy shape: %+v", p["name"])
	}
}

func newScanEnv(t *testing.T) *scanEnv {
	t.Helper()

	baseDir := t.TempDir()
	homeDir := filepath.Join(baseDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("failed to create temp home dir: %v", err)
	}

	// Make config.Load/config.Save resolve inside the test temp home.
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	targetDBPath := filepath.Join(baseDir, "target.db")
	targetDB, err := sql.Open("sqlite3", targetDBPath)
	if err != nil {
		t.Fatalf("failed to open target sqlite db: %v", err)
	}
	t.Cleanup(func() {
		_ = targetDB.Close()
	})

	profile := &config.Profile{
		Name:        "test",
		DatabaseURL: targetDBPath,
		Provider:    "openai",
		OpenAI: config.OpenAIProfile{
			BaseURL: "http://localhost:11434/v1",
		},
		Embedding: config.EmbeddingProfile{
			Provider: "openai",
			BaseURL:  "http://localhost:11434/v1",
		},
		Models: config.Models{
			Intent:    "llama3.1",
			SQL:       "qwen3:0.5b",
			Embedding: "nomic-embed-text",
		},
	}
	if err := config.SaveProfile(profile); err != nil {
		t.Fatalf("failed to save test profile: %v", err)
	}
	if err := config.SetActiveProfile(profile.Name); err != nil {
		t.Fatalf("failed to set active test profile: %v", err)
	}

	storeDBPath, err := config.MetadataDBPath(profile.DatabaseURL)
	if err != nil {
		t.Fatalf("failed to resolve store db path: %v", err)
	}

	return &scanEnv{
		homeDir:      homeDir,
		targetDBPath: targetDBPath,
		storeDBPath:  storeDBPath,
		targetDB:     targetDB,
	}
}

func createInitialSchema(t *testing.T, targetDB *sql.DB) {
	t.Helper()

	applySQL(t, targetDB,
		`CREATE TABLE users (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			email TEXT
		);`,
		`CREATE TABLE products (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			price REAL NOT NULL
		);`,
		`CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			product_id INTEGER,
			total REAL,
			FOREIGN KEY(user_id) REFERENCES users(id),
			FOREIGN KEY(product_id) REFERENCES products(id)
		);`,
	)
}

func modifyOrdersSchema(t *testing.T, targetDB *sql.DB) {
	t.Helper()

	applySQL(t, targetDB,
		`ALTER TABLE orders RENAME TO orders_old;`,
		`CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			product_id INTEGER,
			amount REAL NOT NULL DEFAULT 0,
			status TEXT,
			FOREIGN KEY(user_id) REFERENCES users(id),
			FOREIGN KEY(product_id) REFERENCES products(id)
		);`,
		`INSERT INTO orders (id, user_id, product_id, amount)
		 SELECT id, user_id, product_id, COALESCE(total, 0) FROM orders_old;`,
		`DROP TABLE orders_old;`,
	)
}

func addPaymentsTable(t *testing.T, targetDB *sql.DB) {
	t.Helper()

	applySQL(t, targetDB,
		`CREATE TABLE payments (
			id INTEGER PRIMARY KEY,
			order_id INTEGER NOT NULL,
			amount REAL NOT NULL,
			FOREIGN KEY(order_id) REFERENCES orders(id)
		);`,
	)
}

func dropProductsTable(t *testing.T, targetDB *sql.DB) {
	t.Helper()

	applySQL(t, targetDB,
		`PRAGMA foreign_keys = OFF;`,
		`DROP TABLE IF EXISTS products;`,
		`PRAGMA foreign_keys = ON;`,
	)
}

func applySQL(t *testing.T, dbConn *sql.DB, stmts ...string) {
	t.Helper()

	for _, stmt := range stmts {
		if _, err := dbConn.Exec(stmt); err != nil {
			t.Fatalf("failed to execute SQL %q: %v", stmt, err)
		}
	}
}

func runScanCommand(t *testing.T) {
	t.Helper()

	cmd := newScanCommand()
	if cmd.RunE == nil {
		t.Fatal("scan command RunE is nil")
	}
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("scan command failed: %v", err)
	}
}

func logPhaseTimings(t *testing.T, targetDB *sql.DB) {
	t.Helper()

	ext := &db.DBExtractor{
		DB:     targetDB,
		Driver: "sqlite3",
		Log:    silentLogger(),
	}

	extractStart := time.Now()
	tables, err := ext.ExtractSchema()
	if err != nil {
		t.Fatalf("failed to measure extraction timing: %v", err)
	}
	extractionDuration := time.Since(extractStart)

	hashStart := time.Now()
	for _, table := range tables {
		_ = db.ComputeTableSchemaHash(table)
	}
	hashingDuration := time.Since(hashStart)

	t.Logf("timing extraction=%s hashing=%s", extractionDuration, hashingDuration)
}

func loadStoreSnapshot(t *testing.T, storeDBPath string) map[string]tableSnapshot {
	t.Helper()

	storeDB, err := sql.Open("sqlite3", storeDBPath)
	if err != nil {
		t.Fatalf("failed to open store db: %v", err)
	}
	defer storeDB.Close()

	store := db.NewSQLiteStore(storeDB, silentLogger())
	tables, err := store.GetTables()
	if err != nil {
		t.Fatalf("failed to load store tables: %v", err)
	}

	snapshot := make(map[string]tableSnapshot, len(tables))
	for _, table := range tables {
		cols := make([]string, 0, len(table.Columns))
		for _, col := range table.Columns {
			cols = append(cols, col.Name)
		}
		sort.Strings(cols)

		fks := make([]string, 0, len(table.ForeignKeys))
		for _, fk := range table.ForeignKeys {
			fks = append(fks, fmt.Sprintf("%s.%s->%s.%s", fk.FromTable, fk.FromColumn, fk.ToTable, fk.ToColumn))
		}
		sort.Strings(fks)

		snapshot[table.TableName] = tableSnapshot{
			Hash:        table.SchemaHash,
			Columns:     cols,
			ForeignKeys: fks,
		}
	}

	return snapshot
}

func diffSnapshots(previous, current map[string]tableSnapshot) diffCounts {
	var diff diffCounts

	for tableName, curr := range current {
		prev, exists := previous[tableName]
		if !exists {
			diff.New++
			continue
		}

		if prev.Hash == curr.Hash {
			diff.Unchanged++
		} else {
			diff.Updated++
		}
	}

	for tableName := range previous {
		if _, exists := current[tableName]; !exists {
			diff.Deleted++
		}
	}

	return diff
}

func contains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func getTableIDByName(t *testing.T, storeDBPath, tableName string) int64 {
	t.Helper()

	storeDB, err := sql.Open("sqlite3", storeDBPath)
	if err != nil {
		t.Fatalf("failed to open store db: %v", err)
	}
	defer storeDB.Close()

	var id int64
	if err := storeDB.QueryRow("SELECT id FROM tables WHERE name = ?", tableName).Scan(&id); err != nil {
		t.Fatalf("failed to get table id for %q: %v", tableName, err)
	}

	return id
}

func countColumnsByTableID(t *testing.T, storeDBPath string, tableID int64) int {
	t.Helper()

	storeDB, err := sql.Open("sqlite3", storeDBPath)
	if err != nil {
		t.Fatalf("failed to open store db: %v", err)
	}
	defer storeDB.Close()

	var count int
	if err := storeDB.QueryRow("SELECT COUNT(*) FROM columns WHERE table_id = ?", tableID).Scan(&count); err != nil {
		t.Fatalf("failed to count columns for table_id=%d: %v", tableID, err)
	}

	return count
}

func countRelationshipsByTableName(t *testing.T, storeDBPath, tableName string) int {
	t.Helper()

	storeDB, err := sql.Open("sqlite3", storeDBPath)
	if err != nil {
		t.Fatalf("failed to open store db: %v", err)
	}
	defer storeDB.Close()

	var count int
	if err := storeDB.QueryRow(
		"SELECT COUNT(*) FROM relationships WHERE from_table = ? OR to_table = ?",
		tableName,
		tableName,
	).Scan(&count); err != nil {
		t.Fatalf("failed to count relationships for table=%q: %v", tableName, err)
	}

	return count
}

func countRelationshipsFromTable(t *testing.T, storeDBPath, tableName string) int {
	t.Helper()

	storeDB, err := sql.Open("sqlite3", storeDBPath)
	if err != nil {
		t.Fatalf("failed to open store db: %v", err)
	}
	defer storeDB.Close()

	var count int
	if err := storeDB.QueryRow("SELECT COUNT(*) FROM relationships WHERE from_table = ?", tableName).Scan(&count); err != nil {
		t.Fatalf("failed to count relationships from table=%q: %v", tableName, err)
	}

	return count
}

func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
