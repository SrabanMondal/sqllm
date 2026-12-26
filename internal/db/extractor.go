// Package db provides schema extraction and local storage primitives.
// This file exists in internal/db to define contracts for reading schema metadata from target databases.
package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
)

// ForeignKey describes one directed relationship between two table columns.
type ForeignKey struct {
	FromTable  string
	FromColumn string
	ToTable    string
	ToColumn   string
}

// Column data
type ColumnData struct {
	Name         string
	Type         string
	NotNull      bool
	DefaultVal   *string
	PrimaryKey   bool
	IsForeignKey bool
	RefTable     string
	RefColumn    string
	SemanticHint string
	// Profile describes the column's real data (nil when not profiled yet).
	Profile *ColumnProfile
}

// TableSchema represents the flat schema of a table from the DB.
type TableSchema struct {
	TableName        string
	Label            string
	Columns          []ColumnData
	ForeignKeys      []ForeignKey
	Intent           string
	IntentSource     string
	IntentConfidence float64
	Embedding        []float32
	SchemaHash       string
}

// IncrementalScanResult contains table-level scan change classification.
type IncrementalScanResult struct {
	ChangedTables   []TableSchema
	CurrentTableSet []string
	TotalTables     int
	UnchangedTables int
	UpdatedTables   int
	NewTables       int
}

// SchemaExtractor abstracts metadata extraction from a target SQL database.
type SchemaExtractor interface {
	ExtractSchema() ([]TableSchema, error)
	ExtractSchemaIncremental(existing []TableSchema) (*IncrementalScanResult, error)
}

// DBExtractor connects to a database and extracts schema.
type DBExtractor struct {
	DB     *sql.DB
	Driver string
	Log    *slog.Logger
}

// ExtractSchema extracts tables, columns, and foreign keys.
func (e *DBExtractor) ExtractSchema() ([]TableSchema, error) {
	e.Log.Info("extracting schema")

	switch e.Driver {
	case "postgres":
		return e.extractPostgres()
	case "sqlite3":
		return e.extractSQLite()
	default:
		return nil, fmt.Errorf("unsupported database driver: %s", e.Driver)
	}
}

// ExtractSchemaIncremental extracts the full DB schema and returns only new or updated tables.
func (e *DBExtractor) ExtractSchemaIncremental(existing []TableSchema) (*IncrementalScanResult, error) {
	extracted, err := e.ExtractSchema()
	if err != nil {
		return nil, err
	}

	existingByName := make(map[string]TableSchema, len(existing))
	for _, table := range existing {
		existingByName[table.TableName] = table
	}

	result := &IncrementalScanResult{
		ChangedTables:   make([]TableSchema, 0),
		CurrentTableSet: make([]string, 0, len(extracted)),
		TotalTables:     len(extracted),
	}

	for _, table := range extracted {
		table.SchemaHash = ComputeTableSchemaHash(table)
		result.CurrentTableSet = append(result.CurrentTableSet, table.TableName)

		stored, exists := existingByName[table.TableName]
		if !exists {
			result.NewTables++
			result.ChangedTables = append(result.ChangedTables, table)
			continue
		}

		storedHash := stored.SchemaHash
		if storedHash == "" {
			storedHash = ComputeTableSchemaHash(stored)
		}

		if storedHash == table.SchemaHash {
			result.UnchangedTables++
			continue
		}

		result.UpdatedTables++
		result.ChangedTables = append(result.ChangedTables, table)
	}

	sort.Strings(result.CurrentTableSet)
	return result, nil
}

// ComputeTableSchemaHash produces a deterministic hash for table structure comparison.
func ComputeTableSchemaHash(table TableSchema) string {
	columns := append([]ColumnData(nil), table.Columns...)
	sort.Slice(columns, func(i, j int) bool {
		if columns[i].Name != columns[j].Name {
			return columns[i].Name < columns[j].Name
		}
		if columns[i].Type != columns[j].Type {
			return columns[i].Type < columns[j].Type
		}
		return columns[i].RefColumn < columns[j].RefColumn
	})

	foreignKeys := append([]ForeignKey(nil), table.ForeignKeys...)
	sort.Slice(foreignKeys, func(i, j int) bool {
		if foreignKeys[i].FromTable != foreignKeys[j].FromTable {
			return foreignKeys[i].FromTable < foreignKeys[j].FromTable
		}
		if foreignKeys[i].FromColumn != foreignKeys[j].FromColumn {
			return foreignKeys[i].FromColumn < foreignKeys[j].FromColumn
		}
		if foreignKeys[i].ToTable != foreignKeys[j].ToTable {
			return foreignKeys[i].ToTable < foreignKeys[j].ToTable
		}
		return foreignKeys[i].ToColumn < foreignKeys[j].ToColumn
	})

	hasher := sha256.New()
	_, _ = fmt.Fprintf(hasher, "table|%s\n", table.TableName)
	for _, col := range columns {
		defaultValue := ""
		if col.DefaultVal != nil {
			defaultValue = *col.DefaultVal
		}

		_, _ = fmt.Fprintf(
			hasher,
			"column|%s|%s|%t|%s|%t|%t|%s|%s|%s\n",
			col.Name,
			col.Type,
			col.NotNull,
			defaultValue,
			col.PrimaryKey,
			col.IsForeignKey,
			col.RefTable,
			col.RefColumn,
			col.SemanticHint,
		)
	}

	for _, fk := range foreignKeys {
		_, _ = fmt.Fprintf(
			hasher,
			"fk|%s|%s|%s|%s\n",
			fk.FromTable,
			fk.FromColumn,
			fk.ToTable,
			fk.ToColumn,
		)
	}

	return hex.EncodeToString(hasher.Sum(nil))
}

// postgresColumnsSQL returns one row per column, whatever number of
// constraints the column is part of.
const postgresColumnsSQL = `
	SELECT
		c.table_name,
		c.column_name,
		c.data_type,
		c.is_nullable,
		c.column_default,
		EXISTS (
			SELECT 1 FROM pg_catalog.pg_constraint con
			WHERE con.contype = 'p'
			AND con.conrelid = format('%I.%I', c.table_schema, c.table_name)::regclass
			AND c.ordinal_position::int2 = ANY (con.conkey)
		)
	FROM information_schema.columns c
	WHERE c.table_schema = 'public'
	ORDER BY c.table_name, c.ordinal_position`

// postgresForeignKeysSQL pairs the columns of a foreign key in order. It reads
// pg_constraint: constraint names may repeat across tables, and
// information_schema.constraint_column_usage shows only the user's own tables.
const postgresForeignKeysSQL = `
	SELECT src.relname, a.attname, dst.relname, fa.attname
	FROM pg_catalog.pg_constraint con
	JOIN pg_catalog.pg_class src ON src.oid = con.conrelid
	JOIN pg_catalog.pg_namespace n ON n.oid = src.relnamespace
	JOIN pg_catalog.pg_class dst ON dst.oid = con.confrelid
	CROSS JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS k(col, ref, ord)
	JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.col
	JOIN pg_catalog.pg_attribute fa ON fa.attrelid = con.confrelid AND fa.attnum = k.ref
	WHERE con.contype = 'f' AND n.nspname = 'public'
	ORDER BY src.relname, con.conname, k.ord`

func (e *DBExtractor) extractPostgres() ([]TableSchema, error) {
	rows, err := e.DB.Query(postgresColumnsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tablesMap := make(map[string]*TableSchema)
	var orderedTables []string

	for rows.Next() {
		var tName, cName, cType, isNullable string
		var defaultVal *string
		var primaryKey bool

		if err := rows.Scan(&tName, &cName, &cType, &isNullable, &defaultVal, &primaryKey); err != nil {
			return nil, err
		}

		if _, ok := tablesMap[tName]; !ok {
			tablesMap[tName] = &TableSchema{TableName: tName}
			orderedTables = append(orderedTables, tName)
		}

		col := ColumnData{
			Name:       cName,
			Type:       cType,
			NotNull:    isNullable == "NO",
			DefaultVal: defaultVal,
			PrimaryKey: primaryKey,
		}

		tablesMap[tName].Columns = append(tablesMap[tName].Columns, col)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	fkRows, err := e.DB.Query(postgresForeignKeysSQL)
	if err != nil {
		return nil, err
	}
	defer fkRows.Close()

	for fkRows.Next() {
		var fk ForeignKey
		if err := fkRows.Scan(&fk.FromTable, &fk.FromColumn, &fk.ToTable, &fk.ToColumn); err != nil {
			return nil, err
		}

		if t, ok := tablesMap[fk.FromTable]; ok {
			t.ForeignKeys = append(t.ForeignKeys, fk)
		}
	}

	if err := fkRows.Err(); err != nil {
		return nil, err
	}

	mapForeignKeysToColumns(tablesMap)

	var res []TableSchema
	for _, t := range orderedTables {
		res = append(res, *tablesMap[t])
	}

	return res, nil
}

func (e *DBExtractor) extractSQLite() ([]TableSchema, error) {
	rows, err := e.DB.Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	// fmt.Println("tables: ",tables)
	var res []TableSchema
	for _, tName := range tables {
		ts := TableSchema{TableName: tName}

		cRows, err := e.DB.Query(fmt.Sprintf("PRAGMA table_info(%q)", tName))
		if err == nil {
			for cRows.Next() {
				var cid int
				var name, ctype string
				var notnull int
				var dfltValue *string
				var pk int
				if err := cRows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err == nil {
					// fmt.Printf("Column name: %s\n",name)
					ts.Columns = append(ts.Columns, ColumnData{
						Name:       name,
						Type:       ctype,
						NotNull:    notnull == 1,
						DefaultVal: dfltValue,
						PrimaryKey: pk == 1,
					})
				}
			}
			cRows.Close()
		}

		fkRows, err := e.DB.Query(fmt.Sprintf("PRAGMA foreign_key_list(%q)", tName))
		if err == nil {
			for fkRows.Next() {
				var id, seq int
				var table, from, to string
				var onUpdate, onDelete, match string
				if err := fkRows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err == nil {
					// fmt.Printf("Foreign key: %s.%s -> %s.%s\n", tName, from, table, to)
					ts.ForeignKeys = append(ts.ForeignKeys, ForeignKey{
						FromTable:  tName,
						FromColumn: from,
						ToTable:    table,
						ToColumn:   to,
					})
				}
			}
			fkRows.Close()
		}

		for i := range ts.Columns {
			for _, fk := range ts.ForeignKeys {
				if ts.Columns[i].Name == fk.FromColumn {
					ts.Columns[i].IsForeignKey = true
					ts.Columns[i].RefTable = fk.ToTable
					ts.Columns[i].RefColumn = fk.ToColumn
				}
			}
		}

		res = append(res, ts)
	}

	return res, nil
}

func mapForeignKeysToColumns(tablesMap map[string]*TableSchema) {
	for _, t := range tablesMap {
		for i := range t.Columns {
			for _, fk := range t.ForeignKeys {
				if t.Columns[i].Name == fk.FromColumn {
					t.Columns[i].IsForeignKey = true
					t.Columns[i].RefTable = fk.ToTable
					t.Columns[i].RefColumn = fk.ToColumn
				}
			}
		}
	}
}
