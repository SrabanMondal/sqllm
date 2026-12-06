package bench

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Level is one rung of the schema-scaling curve: the total number of tables
// the padded database should have.
type Level struct {
	Name   string
	Tables int
}

// BuildOptions controls a build.
type BuildOptions struct {
	OutDir       string  // padded databases go to OutDir/<level>/<db>/<db>.sqlite
	ManifestDir  string  // manifests go to ManifestDir/<level>/<db>.json
	Seed         int64   // same seed, same build
	NearDupShare float64 // share of added tables that are near-duplicates
	MaxRows      int     // rows copied per distractor table
	QueryTimeout time.Duration
	Logf         func(format string, args ...any)
}

// DistractorRecord is one added table, as written to the manifest.
type DistractorRecord struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	OriginDataset string `json:"origin_dataset"`
	OriginDB      string `json:"origin_db"`
	OriginTable   string `json:"origin_table"`
	Transform     string `json:"transform,omitempty"`
	Rows          int64  `json:"rows"`
}

// Manifest records exactly what a padded database contains.
type Manifest struct {
	Dataset          string             `json:"dataset"`
	DBID             string             `json:"db_id"`
	Level            string             `json:"level"`
	Seed             int64              `json:"seed"`
	OriginalTables   int                `json:"original_tables"`
	TotalTables      int                `json:"total_tables"`
	NearDuplicates   int                `json:"near_duplicates"`
	Unrelated        int                `json:"unrelated"`
	DDLTokensApprox  int                `json:"ddl_tokens_approx"` // CREATE TABLE text only, ~4 chars per token; prompts with descriptions are larger
	GoldChecked      int                `json:"gold_checked"`
	GoldUnverified   []string           `json:"gold_unverified,omitempty"`
	EmptyDistractors int                `json:"empty_distractors"`
	Distractors      []DistractorRecord `json:"distractors"`
	BuiltAt          string             `json:"built_at"`
}

// GoldCache holds the original database's gold row sets so later levels skip
// re-running them on the original.
type GoldCache map[string]map[string]struct{}

// Build pads one target database up to a level and validates it.
func Build(ds Dataset, dbID string, lvl Level, unrelated []TableSource, nearDup TableSource,
	gold []Question, cache GoldCache, opts BuildOptions) (*Manifest, error) {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	srcPath, err := ds.DatabasePath(dbID)
	if err != nil {
		return nil, err
	}
	target, err := readTarget(ds.Name(), dbID, srcPath)
	if err != nil {
		return nil, err
	}
	toAdd := lvl.Tables - len(target.Tables)
	if toAdd <= 0 {
		return nil, fmt.Errorf("%s already has %d tables, level %s asks for %d", dbID, len(target.Tables), lvl.Name, lvl.Tables)
	}
	rng := rand.New(rand.NewSource(opts.Seed ^ int64(hashString(dbID+"|"+lvl.Name))))

	// Pick near-duplicates first, then fill the rest with whole unrelated databases.
	var picked []TableGroup
	nearWant := int(math.Round(opts.NearDupShare * float64(toAdd)))
	if nearDup != nil && nearWant > 0 {
		groups, err := nearDup.Groups(target, rng)
		if err != nil {
			return nil, err
		}
		rng.Shuffle(len(groups), func(i, j int) { groups[i], groups[j] = groups[j], groups[i] })
		if nearWant > len(groups) {
			nearWant = len(groups)
		}
		picked = append(picked, groups[:nearWant]...)
	}
	remaining := toAdd - nearWant
	var pool []TableGroup
	for _, s := range unrelated {
		g, err := s.Groups(target, rng)
		if err != nil {
			return nil, err
		}
		pool = append(pool, g...)
	}
	rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	for _, g := range pool {
		if remaining <= 0 {
			break
		}
		if len(g.Tables) <= remaining {
			picked = append(picked, g)
			remaining -= len(g.Tables)
		}
	}

	outPath := filepath.Join(opts.OutDir, lvl.Name, dbID, dbID+".sqlite")
	if err := copyFile(srcPath, outPath); err != nil {
		return nil, err
	}
	m := &Manifest{
		Dataset: ds.Name(), DBID: dbID, Level: lvl.Name, Seed: opts.Seed,
		OriginalTables: len(target.Tables), BuiltAt: time.Now().Format(time.RFC3339),
	}
	if err := addTables(outPath, target, picked, opts.MaxRows, m, logf); err != nil {
		return nil, err
	}
	m.TotalTables = m.OriginalTables + len(m.Distractors)

	if err := validateGold(srcPath, outPath, dbID, gold, cache, opts.QueryTimeout, m, logf); err != nil {
		return nil, err
	}
	if err := writeManifest(opts.ManifestDir, m); err != nil {
		return nil, err
	}
	return m, nil
}

func readTarget(dataset, dbID, path string) (Target, error) {
	g, err := readGroup(dataset, dbID, path)
	if err != nil {
		return Target{}, err
	}
	t := Target{Dataset: dataset, DBID: dbID, Path: path}
	for _, s := range g.Tables {
		t.Tables = append(t.Tables, s.Schema)
	}
	return t, nil
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

func addTables(outPath string, target Target, groups []TableGroup, maxRows int, m *Manifest, logf func(string, ...any)) error {
	db, err := sql.Open("sqlite3", "file:"+toSlash(outPath))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // ATTACH and PRAGMAs are per connection
	// Tables are copied group by group in any order, with sampled rows, so
	// foreign-key checks would reject valid copies. The keys stay declared.
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}

	taken := map[string]bool{}
	var schemaChars int
	for _, t := range target.Tables {
		taken[strings.ToLower(t.Name)] = true
		schemaChars += len(createSQL(t))
	}

	for _, g := range groups {
		// Resolve name collisions inside this group, then rewrite references.
		renames := map[string]string{}
		for _, spec := range g.Tables {
			name := spec.Name
			if taken[strings.ToLower(name)] {
				base := name + "_" + strings.Trim(nonWord.ReplaceAllString(strings.ToLower(spec.OriginDB), "_"), "_")
				name = base
				for i := 2; taken[strings.ToLower(name)]; i++ {
					name = fmt.Sprintf("%s_%d", base, i)
				}
			}
			taken[strings.ToLower(name)] = true
			renames[strings.ToLower(spec.OriginTable)] = name
		}

		if _, err := db.Exec(`ATTACH DATABASE ? AS src`, "file:"+toSlash(g.OriginPath)+"?mode=ro"); err != nil {
			return fmt.Errorf("attach %s: %w", g.OriginPath, err)
		}
		for _, spec := range g.Tables {
			finalName := renames[strings.ToLower(spec.OriginTable)]
			ts, srcCols, dstCols := transformSchema(spec, finalName, renames, spec.Kind == KindUnrelated)
			if _, err := db.Exec(createSQL(ts)); err != nil {
				_, _ = db.Exec(`DETACH DATABASE src`)
				return fmt.Errorf("create %s: %w", finalName, err)
			}
			rows, err := copyRows(db, spec, finalName, srcCols, dstCols, maxRows)
			if err != nil {
				logf("  warn: rows for %s not copied: %v", finalName, err)
			}
			if rows == 0 {
				m.EmptyDistractors++
			}
			schemaChars += len(createSQL(ts))
			m.Distractors = append(m.Distractors, DistractorRecord{
				Name: finalName, Kind: spec.Kind, OriginDataset: spec.OriginDataset,
				OriginDB: spec.OriginDB, OriginTable: spec.OriginTable, Transform: spec.Transform, Rows: rows,
			})
			if spec.Kind == KindNearDuplicate {
				m.NearDuplicates++
			} else {
				m.Unrelated++
			}
		}
		if _, err := db.Exec(`DETACH DATABASE src`); err != nil {
			return err
		}
	}
	m.DDLTokensApprox = schemaChars / 4
	return nil
}

// transformSchema renames the table, applies column drops and renames, and
// rewrites foreign keys. Unrelated groups rewrite references to renamed
// tables of the same group; near-duplicates keep pointing at the canonical
// target tables.
func transformSchema(spec TableSpec, finalName string, renames map[string]string, rewriteRefs bool) (TableSchema, []string, []string) {
	drop := map[string]bool{}
	for _, d := range spec.DropColumns {
		drop[strings.ToLower(d)] = true
	}
	ts := TableSchema{Name: finalName}
	var srcCols, dstCols []string
	for _, c := range spec.Schema.Columns {
		if drop[strings.ToLower(c.Name)] {
			continue
		}
		nc := c
		if nn, ok := spec.RenameColumns[c.Name]; ok {
			nc.Name = nn
		}
		ts.Columns = append(ts.Columns, nc)
		srcCols = append(srcCols, quoteIdent(c.Name))
		dstCols = append(dstCols, quoteIdent(nc.Name))
	}
	for _, fk := range spec.Schema.FKs {
		if drop[strings.ToLower(fk.From)] {
			continue
		}
		nf := fk
		if nn, ok := spec.RenameColumns[fk.From]; ok {
			nf.From = nn
		}
		if rewriteRefs {
			if nn, ok := renames[strings.ToLower(fk.ToTable)]; ok {
				nf.ToTable = nn
			}
		}
		ts.FKs = append(ts.FKs, nf)
	}
	return ts, srcCols, dstCols
}

func copyRows(db *sql.DB, spec TableSpec, finalName string, srcCols, dstCols []string, maxRows int) (int64, error) {
	if len(srcCols) == 0 {
		return 0, nil
	}
	insert := "INSERT INTO main." + quoteIdent(finalName) + " (" + strings.Join(dstCols, ", ") + ") SELECT " +
		strings.Join(srcCols, ", ") + " FROM src." + quoteIdent(spec.OriginTable)
	where := ""
	if spec.RowFilter != "" {
		where = " WHERE " + spec.RowFilter
	}
	res, err := db.Exec(insert + where + fmt.Sprintf(" ORDER BY rowid LIMIT %d", maxRows))
	if err != nil {
		// WITHOUT ROWID tables have no rowid: copy a plain slice instead.
		res, err = db.Exec(insert + fmt.Sprintf(" LIMIT %d", maxRows))
		if err != nil {
			return 0, err
		}
	}
	return res.RowsAffected()
}

func validateGold(origPath, paddedPath, dbID string, gold []Question, cache GoldCache, timeout time.Duration,
	m *Manifest, logf func(string, ...any)) error {
	orig, err := sql.Open("sqlite3", "file:"+toSlash(origPath)+"?mode=ro")
	if err != nil {
		return err
	}
	defer orig.Close()
	padded, err := sql.Open("sqlite3", "file:"+toSlash(paddedPath)+"?mode=ro")
	if err != nil {
		return err
	}
	defer padded.Close()

	for _, q := range gold {
		if q.DBID != dbID {
			continue
		}
		want, ok := cache[q.ID]
		if !ok {
			want, err = RowSet(orig, q.GoldSQL, timeout)
			if err != nil {
				m.GoldUnverified = append(m.GoldUnverified, q.ID+": original: "+err.Error())
				continue
			}
			cache[q.ID] = want
		}
		got, err := RowSet(padded, q.GoldSQL, timeout)
		if err != nil {
			m.GoldUnverified = append(m.GoldUnverified, q.ID+": padded: "+err.Error())
			continue
		}
		if !SameRowSet(want, got) {
			return fmt.Errorf("gold query %s returns different rows on the padded %s database", q.ID, dbID)
		}
		m.GoldChecked++
	}
	logf("  gold checked: %d, unverified: %d", m.GoldChecked, len(m.GoldUnverified))
	return nil
}

func writeManifest(dir string, m *Manifest) error {
	p := filepath.Join(dir, m.Level, m.DBID+".json")
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0644)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func hashString(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
