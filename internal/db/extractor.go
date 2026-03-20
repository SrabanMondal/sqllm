// Package db provides schema extraction and local storage primitives.
// This file exists in internal/db to define contracts for reading schema metadata from target databases.
package db

import (
	"database/sql"
	"fmt"
	"log/slog"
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
}

// TableSchema represents the flat schema of a table from the DB.
type TableSchema struct {
	TableName        string
	Columns          []ColumnData
	ForeignKeys      []ForeignKey
	Intent           string
	IntentSource     string
	IntentConfidence float64
	Embedding        []float32
}

// SchemaExtractor abstracts metadata extraction from a target SQL database.
type SchemaExtractor interface {
	ExtractSchema() ([]TableSchema, error)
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

	switch e.Driver{
		case "postgres":
			return  e.extractPostgres()
		case "sqlite3":
			return  e.extractSQLite()
		default:
			return  nil, fmt.Errorf("unsupported database driver: %s", e.Driver)
	}
}

func (e *DBExtractor) extractPostgres() ([]TableSchema, error) {
	rows, err := e.DB.Query(`
		SELECT 
			c.table_name,
			c.column_name,
			c.data_type,
			c.is_nullable,
			c.column_default,
			COALESCE(tc.constraint_type, '')
		FROM information_schema.columns c
		LEFT JOIN information_schema.key_column_usage kcu
			ON c.table_name = kcu.table_name 
			AND c.column_name = kcu.column_name
			AND c.table_schema = kcu.table_schema
		LEFT JOIN information_schema.table_constraints tc
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		WHERE c.table_schema = 'public'
		ORDER BY c.table_name, c.ordinal_position
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tablesMap := make(map[string]*TableSchema)
	var orderedTables []string

	for rows.Next() {
		var tName, cName, cType, isNullable string
		var defaultVal *string
		var constraintType string

		if err := rows.Scan(&tName, &cName, &cType, &isNullable, &defaultVal, &constraintType); err != nil {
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
			PrimaryKey: constraintType == "PRIMARY KEY",
		}

		tablesMap[tName].Columns = append(tablesMap[tName].Columns, col)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}


	fkRows, err := e.DB.Query(`
		SELECT
			tc.table_name, 
			kcu.column_name, 
			ccu.table_name AS foreign_table_name, 
			ccu.column_name AS foreign_column_name
		FROM information_schema.table_constraints AS tc 
		JOIN information_schema.key_column_usage AS kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage AS ccu
			ON ccu.constraint_name = tc.constraint_name
			AND ccu.table_schema = tc.table_schema
		WHERE tc.constraint_type = 'FOREIGN KEY' 
		AND tc.table_schema = 'public'
	`)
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
