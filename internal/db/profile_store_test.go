package db

import (
	"database/sql"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
)

// An old store (no profile columns) is migrated in place: its tables,
// embeddings and intents stay, profiles read as missing, and profiles saved
// afterwards come back from GetTables and GetTableByName.
func TestProfileStoreMigratesOldStoreAndRoundTrips(t *testing.T) {
	conn, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "old.meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, s := range []string{
		`CREATE TABLE tables (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE NOT NULL, label TEXT,
			intent TEXT, intent_source TEXT, intent_confidence REAL, embedding BLOB, hash TEXT)`,
		`CREATE TABLE columns (id INTEGER PRIMARY KEY AUTOINCREMENT, table_id INTEGER NOT NULL, name TEXT NOT NULL,
			type TEXT, not_null BOOLEAN, default_value TEXT, primary_key BOOLEAN, is_foreign_key BOOLEAN,
			ref_table TEXT, ref_column TEXT, semantic_hint TEXT)`,
		`CREATE TABLE relationships (from_table TEXT, to_table TEXT, from_column TEXT, to_column TEXT)`,
		`INSERT INTO tables (name, intent, intent_source, intent_confidence, hash) VALUES ('patients', 'people', 'manual', 1, 'h1')`,
		`INSERT INTO columns (table_id, name, type, not_null, primary_key, is_foreign_key)
			VALUES (1, 'sex', 'TEXT', 0, 0, 0), (1, 'age', 'INTEGER', 0, 0, 0)`,
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	store := NewSQLiteStore(conn, slog.New(slog.DiscardHandler))
	if err := store.SaveEmbedding("patients", []float32{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := store.InitSchema(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	need, err := store.TablesNeedingProfiles(PrivacySamples)
	if err != nil || !reflect.DeepEqual(need, []string{"patients"}) {
		t.Fatalf("need = %v, %v", need, err)
	}
	before, err := store.GetTables()
	if err != nil || len(before) != 1 || before[0].Columns[0].Profile != nil {
		t.Fatalf("before: %+v %v", before, err)
	}

	sex := &ColumnProfile{Privacy: PrivacySamples, SampledRows: 10, TableRows: 10, NullFraction: 0.2, EmptyFraction: 0.2,
		DistinctCount: 3, Min: "", Max: "M", TopValues: []ValueCount{{"F", 4}, {"", 2}}}
	age := &ColumnProfile{Privacy: PrivacySamples, SampledRows: 10, TableRows: -1, DistinctCount: 1000, DistinctCapped: true,
		Min: "20", Max: "29", Masked: true}
	if err := store.SaveProfiles([]TableProfiles{{Table: "patients", Privacy: PrivacySamples,
		Columns: map[string]*ColumnProfile{"sex": sex, "age": age}}, {Table: "gone", Privacy: PrivacySamples}}); err != nil {
		t.Fatal(err)
	}
	if need, _ := store.TablesNeedingProfiles(PrivacySamples); len(need) != 0 {
		t.Errorf("still needs profiles: %v", need)
	}
	if need, _ := store.TablesNeedingProfiles(PrivacyShape); len(need) != 1 {
		t.Errorf("another mode should need profiles: %v", need)
	}

	got, err := store.GetTableByName("patients")
	if err != nil || got == nil {
		t.Fatal(err)
	}
	if got.Intent != "people" || len(got.Embedding) != 2 || got.SchemaHash != "h1" {
		t.Errorf("migration lost data: %+v", got)
	}
	byName := map[string]*ColumnProfile{}
	for _, c := range got.Columns {
		byName[c.Name] = c.Profile
	}
	if !reflect.DeepEqual(byName["sex"], sex) || !reflect.DeepEqual(byName["age"], age) {
		t.Errorf("round trip: sex %+v age %+v", byName["sex"], byName["age"])
	}

	// SaveTables keeps profiles carried on the columns, and their mode.
	all, _ := store.GetTables()
	all[0].TableName = "patients2"
	if err := store.SaveTables(all); err != nil {
		t.Fatal(err)
	}
	modes, _ := store.ProfilePrivacies()
	if modes["patients2"] != PrivacySamples {
		t.Errorf("mode after SaveTables = %q", modes["patients2"])
	}
	p2, _ := store.GetTableByName("patients2")
	if p2 == nil || p2.Columns[0].Profile == nil {
		t.Fatalf("SaveTables dropped profiles: %+v", p2)
	}

	// Schema mode clears profiles but records the mode.
	if err := store.SaveProfiles([]TableProfiles{{Table: "patients", Privacy: PrivacySchema}}); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetTableByName("patients")
	for _, c := range got.Columns {
		if c.Profile != nil {
			t.Errorf("%s keeps a profile in schema mode", c.Name)
		}
	}
	if need, _ := store.TablesNeedingProfiles(PrivacySchema); len(need) != 1 || need[0] != "patients2" {
		t.Errorf("need after schema = %v", need)
	}
}

func TestParsePrivacy(t *testing.T) {
	for in, want := range map[string]string{"": PrivacySamples, " Shape ": PrivacyShape, "schema": PrivacySchema} {
		if got, err := ParsePrivacy(in); err != nil || got != want {
			t.Errorf("ParsePrivacy(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParsePrivacy("everything"); err == nil {
		t.Error("unknown mode accepted")
	}
}
