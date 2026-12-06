package bench

import (
	"database/sql"
	"fmt"
	"strings"
)

// Column is one column as SQLite reports it.
type Column struct {
	Name    string
	Type    string
	NotNull bool
	PK      int // position in the primary key, 0 when not part of it
}

// ForeignKey is one column-level reference.
type ForeignKey struct {
	From     string
	ToTable  string
	ToColumn string // empty: the referenced table's primary key
}

// TableSchema is enough to recreate a table without its original DDL.
type TableSchema struct {
	Name    string
	Columns []Column
	FKs     []ForeignKey
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// userTables lists ordinary tables in a schema ("main" or an attached name).
func userTables(db *sql.DB, schema string) ([]string, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT name FROM %s.sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%%' ORDER BY name`, schema))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// readSchema reads one table's columns and foreign keys through PRAGMAs.
func readSchema(db *sql.DB, schema, table string) (TableSchema, error) {
	ts := TableSchema{Name: table}
	rows, err := db.Query(fmt.Sprintf(`PRAGMA %s.table_info(%s)`, schema, quoteIdent(table)))
	if err != nil {
		return ts, err
	}
	for rows.Next() {
		var cid int
		var c Column
		var notnull int
		var dflt any
		if err := rows.Scan(&cid, &c.Name, &c.Type, &notnull, &dflt, &c.PK); err != nil {
			rows.Close()
			return ts, err
		}
		c.NotNull = notnull == 1
		ts.Columns = append(ts.Columns, c)
	}
	rows.Close()

	fkRows, err := db.Query(fmt.Sprintf(`PRAGMA %s.foreign_key_list(%s)`, schema, quoteIdent(table)))
	if err != nil {
		return ts, err
	}
	defer fkRows.Close()
	for fkRows.Next() {
		var id, seq int
		var toTable, from string
		var to sql.NullString
		var onUpdate, onDelete, match any
		if err := fkRows.Scan(&id, &seq, &toTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			return ts, err
		}
		ts.FKs = append(ts.FKs, ForeignKey{From: from, ToTable: toTable, ToColumn: to.String})
	}
	return ts, fkRows.Err()
}

// createSQL renders CREATE TABLE for a schema, with table and referenced-table
// names already rewritten by the caller.
func createSQL(ts TableSchema) string {
	var parts []string
	var pk []Column
	for _, c := range ts.Columns {
		p := quoteIdent(c.Name)
		if strings.TrimSpace(c.Type) != "" {
			p += " " + c.Type
		}
		if c.NotNull {
			p += " NOT NULL"
		}
		parts = append(parts, p)
		if c.PK > 0 {
			pk = append(pk, c)
		}
	}
	if len(pk) > 0 {
		ordered := make([]string, len(pk))
		for _, c := range pk {
			if c.PK-1 < len(ordered) {
				ordered[c.PK-1] = quoteIdent(c.Name)
			}
		}
		parts = append(parts, "PRIMARY KEY ("+strings.Join(nonEmpty(ordered), ", ")+")")
	}
	for _, fk := range ts.FKs {
		ref := "REFERENCES " + quoteIdent(fk.ToTable)
		if fk.ToColumn != "" {
			ref += " (" + quoteIdent(fk.ToColumn) + ")"
		}
		parts = append(parts, "FOREIGN KEY ("+quoteIdent(fk.From)+") "+ref)
	}
	return "CREATE TABLE " + quoteIdent(ts.Name) + " (\n  " + strings.Join(parts, ",\n  ") + "\n)"
}

func nonEmpty(ss []string) []string {
	out := ss[:0]
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
