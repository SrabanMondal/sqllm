package bench

import (
	"database/sql"
	"fmt"
	"math/rand"
	"sort"
	"strings"
)

// Distractor kinds.
const (
	KindUnrelated     = "unrelated"
	KindNearDuplicate = "near_duplicate"
)

// Target is the database being padded.
type Target struct {
	Dataset string
	DBID    string
	Path    string
	Tables  []TableSchema
}

// TableSpec describes one distractor table to create.
type TableSpec struct {
	Name          string // wanted name; the builder renames it on a collision
	Kind          string
	OriginDataset string
	OriginDB      string
	OriginTable   string
	Schema        TableSchema       // source schema, names as in the source
	DropColumns   []string          // near-duplicates only
	RenameColumns map[string]string // near-duplicates only: old -> new
	RowFilter     string            // SQL condition on the source rows ("" = none)
	Transform     string            // human-readable summary for the manifest
}

// TableGroup is a set of tables created together from one source database, so
// foreign keys inside the group still resolve after renames.
type TableGroup struct {
	OriginPath string
	Tables     []TableSpec
}

// TableSource supplies distractor tables for a target.
type TableSource interface {
	Name() string
	Groups(t Target, rng *rand.Rand) ([]TableGroup, error)
}

// ---------- whole databases from a dataset ----------

// DatabaseTables offers every other database of a dataset, one group per
// database (whole databases keep their foreign keys intact).
type DatabaseTables struct {
	DS    Dataset
	cache []TableGroup
}

func (s *DatabaseTables) Name() string { return s.DS.Name() + "_databases" }

func (s *DatabaseTables) Groups(t Target, _ *rand.Rand) ([]TableGroup, error) {
	if s.cache == nil {
		ids, err := s.DS.DBIDs()
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			p, err := s.DS.DatabasePath(id)
			if err != nil {
				return nil, err
			}
			g, err := readGroup(s.DS.Name(), id, p)
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", s.DS.Name(), id, err)
			}
			if len(g.Tables) > 0 {
				s.cache = append(s.cache, g)
			}
		}
	}
	out := make([]TableGroup, 0, len(s.cache))
	for _, g := range s.cache {
		if g.Tables[0].OriginDataset == t.Dataset && g.Tables[0].OriginDB == t.DBID {
			continue // never pad a database with itself
		}
		out = append(out, g)
	}
	return out, nil
}

func readGroup(dataset, dbID, path string) (TableGroup, error) {
	db, err := sql.Open("sqlite3", "file:"+toSlash(path)+"?mode=ro")
	if err != nil {
		return TableGroup{}, err
	}
	defer db.Close()
	names, err := userTables(db, "main")
	if err != nil {
		return TableGroup{}, err
	}
	g := TableGroup{OriginPath: path}
	for _, n := range names {
		ts, err := readSchema(db, "main", n)
		if err != nil {
			return TableGroup{}, err
		}
		g.Tables = append(g.Tables, TableSpec{
			Name: n, Kind: KindUnrelated, OriginDataset: dataset, OriginDB: dbID, OriginTable: n, Schema: ts,
		})
	}
	return g, nil
}

// ---------- near-duplicates of the target's own tables ----------

// NearDuplicates makes variants of the target's tables the way real
// warehouses grow (archives, staging, backups, new versions). Every variant
// keeps a subset of rows that leaves out rowid 1, so a query on a variant
// cannot return exactly the canonical table's answer by accident.
type NearDuplicates struct{}

func (NearDuplicates) Name() string { return "near_duplicates" }

type variant struct {
	name   func(string) string
	filter string
	drop   bool   // drop one non-key column
	rename string // "prefix:" or "suffix:" applied to one non-key column
	label  string
}

var variants = []variant{
	{name: func(n string) string { return n + "_archive_2019" }, filter: "rowid % 3 = 0", label: "archive, every 3rd row"},
	{name: func(n string) string { return "stg_" + n }, filter: "rowid % 3 = 2", rename: "prefix:src_", label: "staging, one column renamed"},
	{name: func(n string) string { return n + "_backup" }, filter: "rowid % 3 != 1", label: "backup, 2/3 of rows"},
	{name: func(n string) string { return n + "_v2" }, filter: "rowid % 2 = 0", drop: true, rename: "suffix:_new", label: "v2, one column dropped and one renamed"},
	{name: func(n string) string { return n + "_snapshot" }, filter: "rowid % 4 = 0", label: "snapshot, every 4th row"},
}

func (NearDuplicates) Groups(t Target, rng *rand.Rand) ([]TableGroup, error) {
	var out []TableGroup
	for _, ts := range t.Tables {
		for _, v := range variants {
			spec := TableSpec{
				Name: v.name(ts.Name), Kind: KindNearDuplicate,
				OriginDataset: t.Dataset, OriginDB: t.DBID, OriginTable: ts.Name,
				Schema: ts, RowFilter: v.filter, Transform: v.label,
			}
			free := nonKeyColumns(ts)
			rng.Shuffle(len(free), func(i, j int) { free[i], free[j] = free[j], free[i] })
			if v.drop && len(free) > 1 {
				spec.DropColumns = []string{free[0]}
				free = free[1:]
			}
			if v.rename != "" && len(free) > 0 {
				col := free[0]
				newName := col
				if strings.HasPrefix(v.rename, "prefix:") {
					newName = strings.TrimPrefix(v.rename, "prefix:") + col
				} else {
					newName = col + strings.TrimPrefix(v.rename, "suffix:")
				}
				spec.RenameColumns = map[string]string{col: newName}
			}
			out = append(out, TableGroup{OriginPath: t.Path, Tables: []TableSpec{spec}})
		}
	}
	return out, nil
}

// nonKeyColumns are columns that are neither primary-key nor foreign-key
// columns, sorted so the random choice is reproducible.
func nonKeyColumns(ts TableSchema) []string {
	fk := map[string]bool{}
	for _, f := range ts.FKs {
		fk[strings.ToLower(f.From)] = true
	}
	var out []string
	for _, c := range ts.Columns {
		if c.PK == 0 && !fk[strings.ToLower(c.Name)] {
			out = append(out, c.Name)
		}
	}
	sort.Strings(out)
	return out
}

func toSlash(p string) string { return strings.ReplaceAll(p, `\`, "/") }
