package bench

import (
	"bufio"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ncruces/go-sqlite3"
)

// ---------- Spider 2.0-Snow, table finding only ----------

// Spider2Snow adapts Spider 2.0-Snow for a local test of table finding
// (schema linking): its databases live on Snowflake and cannot run here, but
// the repository ships every table's metadata (columns, types, descriptions,
// a few sample rows) and, for each task, the gold tables its answer uses.
//
// BuildSnowSample turns one database's metadata into a local SQLite file with
// the same tables and columns and the sample rows, so sqllm's stores, folders
// and agent tools work on it unchanged. A prediction is scored by the tables
// its SQL reads (SnowTablesRead) against the gold tables; nothing is checked
// against real data.
//
// Root is the spider2-snow folder (spider2-snow.jsonl, resource/databases,
// resource/documents); GoldTables is methods/gold-tables/spider2-snow-gold-tables.jsonl;
// GoldTablesPath and DBRoot: the gold-table list; DBRoot holds the built samples as <db>/<db>.sqlite.
//
// Question IDs are a prefix code times 10000 plus the instance number:
// sf001 → 10001, sf_bq011 → 20011, sf_ga001 → 30001, sf_local004 → 40004.
type Spider2Snow struct {
	Root           string
	GoldTablesPath string
	DBRoot         string
}

func (Spider2Snow) Name() string { return "spider2-snow" }

var snowID = regexp.MustCompile(`^sf(_bq|_ga|_local)?(\d{3})$`)

var snowPrefixCode = map[string]int{"": 1, "_bq": 2, "_ga": 3, "_local": 4}

// SnowQuestionID is the integer question ID of a Spider 2.0-Snow instance id.
func SnowQuestionID(inst string) (int, bool) {
	m := snowID.FindStringSubmatch(inst)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.Atoi(m[2])
	return snowPrefixCode[m[1]]*10000 + n, true
}

// SnowInstanceID turns a question ID back into the instance id.
func SnowInstanceID(id string) string {
	n, err := strconv.Atoi(id)
	if err != nil {
		return id
	}
	for p, c := range snowPrefixCode {
		if n/10000 == c {
			return fmt.Sprintf("sf%s%03d", p, n%10000)
		}
	}
	return id
}

// SnowSampleNote is added to every question: the local database holds only
// sample rows, and table names carry their schema.
const SnowSampleNote = "Note: this is a local copy of a Snowflake database with only a few sample rows per table, " +
	"so query results here are not the real answer; write the query that would answer the question on the full data. " +
	"Table names are <SCHEMA>.<TABLE> and must be double-quoted in SQL, e.g. SELECT * FROM \"SCHEMA.TABLE\"."

func (s Spider2Snow) metaRoot() string { return filepath.Join(s.Root, "resource", "databases") }

// Questions reads the Snow tasks; external-knowledge documents become evidence.
func (s Spider2Snow) Questions() ([]Question, error) {
	f, err := os.Open(filepath.Join(s.Root, "spider2-snow.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("spider2-snow questions: %w", err)
	}
	defer f.Close()
	var out []Question
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r struct {
			InstanceID        string  `json:"instance_id"`
			Instruction       string  `json:"instruction"`
			DBID              string  `json:"db_id"`
			ExternalKnowledge *string `json:"external_knowledge"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("spider2-snow questions: %w", err)
		}
		id, ok := SnowQuestionID(r.InstanceID)
		if !ok {
			return nil, fmt.Errorf("spider2-snow: unexpected instance id %q", r.InstanceID)
		}
		q := Question{ID: strconv.Itoa(id), DBID: r.DBID, Text: r.Instruction + "\n\n" + SnowSampleNote, Difficulty: "snow"}
		if r.ExternalKnowledge != nil && strings.TrimSpace(*r.ExternalKnowledge) != "" {
			doc, err := os.ReadFile(filepath.Join(s.Root, "resource", "documents", *r.ExternalKnowledge))
			if err != nil {
				return nil, fmt.Errorf("%s: external knowledge: %w", r.InstanceID, err)
			}
			q.Evidence = strings.TrimSpace(string(doc))
		}
		out = append(out, q)
	}
	return out, sc.Err()
}

func (s Spider2Snow) DBIDs() ([]string, error) { return dbDirs(s.DBRoot) }

func (s Spider2Snow) DatabasePath(dbID string) (string, error) {
	return existing(filepath.Join(s.DBRoot, dbID, dbID+".sqlite"))
}

// GoldTables returns the gold tables of a question as local table names
// (SCHEMA.TABLE, lower-cased) of its own database, and those of other
// databases (DB.SCHEMA.TABLE), which a local copy cannot hold.
func (s Spider2Snow) GoldTables(q Question) (local, other []string, err error) {
	f, err := os.Open(s.GoldTablesPath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	inst := SnowInstanceID(q.ID)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var r struct {
			InstanceID string   `json:"instance_id"`
			GoldTables []string `json:"gold_tables"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.InstanceID != inst {
			continue
		}
		seen := map[string]bool{}
		for _, t := range r.GoldTables {
			parts := strings.SplitN(t, ".", 2)
			if len(parts) == 2 && strings.EqualFold(parts[0], q.DBID) {
				name := strings.ToLower(parts[1])
				if !seen[name] {
					seen[name] = true
					local = append(local, name)
				}
			} else {
				other = append(other, t)
			}
		}
		sort.Strings(local)
		return local, other, nil
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	return nil, nil, fmt.Errorf("%s: no gold tables", inst)
}

// ColumnDescriptions gives the metadata's column descriptions of one table
// (named SCHEMA.TABLE), so stores get hints and embeddings from them.
func (s Spider2Snow) ColumnDescriptions(dbID, table string) (map[string]ColumnDesc, error) {
	schema, name, ok := strings.Cut(table, ".")
	if !ok {
		return map[string]ColumnDesc{}, nil
	}
	m, err := readSnowTableJSON(filepath.Join(s.metaRoot(), dbID, schema, name+".json"))
	if err != nil || m == nil {
		return map[string]ColumnDesc{}, nil
	}
	out := map[string]ColumnDesc{}
	for i, c := range m.ColumnNames {
		if i < len(m.Descriptions) && strings.TrimSpace(m.Descriptions[i]) != "" {
			out[strings.ToLower(c)] = ColumnDesc{Original: c, Description: m.Descriptions[i]}
		}
	}
	return out, nil
}

type snowTableJSON struct {
	TableName    string           `json:"table_name"`
	ColumnNames  []string         `json:"column_names"`
	ColumnTypes  []string         `json:"column_types"`
	Descriptions []string         `json:"description"`
	SampleRows   []map[string]any `json:"sample_rows"`
}

func readSnowTableJSON(path string) (*snowTableJSON, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m snowTableJSON
	if err := json.Unmarshal(pythonJSONToStrict(data), &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

// pythonJSONToStrict replaces the bare NaN, Infinity and -Infinity tokens
// Python's json module writes (outside strings) with null.
func pythonJSONToStrict(b []byte) []byte {
	out := make([]byte, 0, len(b))
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		matched := false
		for _, tok := range []string{"-Infinity", "Infinity", "NaN"} {
			if strings.HasPrefix(string(b[i:min(len(b), i+len(tok))]), tok) {
				out = append(out, "null"...)
				i += len(tok) - 1
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, c)
		}
	}
	return out
}

// snowDDLColumn matches one column line of a Snowflake CREATE TABLE.
var snowDDLColumn = regexp.MustCompile(`^\s*"([^"]+)"\s+([^,]+?)\s*,?\s*$`)

// BuildSnowSample writes <DBRoot>/<db>/<db>.sqlite from the database's
// metadata: every table listed in the schemas' DDL.csv (named SCHEMA.TABLE),
// with its columns (from the table's JSON when there is one, else from the
// DDL) and the JSON's sample rows. It returns the number of tables. An
// existing file is kept.
func (s Spider2Snow) BuildSnowSample(dbID string) (int, error) {
	out := filepath.Join(s.DBRoot, dbID, dbID+".sqlite")
	if _, err := os.Stat(out); err == nil {
		return -1, nil
	}
	dbDir := filepath.Join(s.metaRoot(), dbID)
	schemas, err := os.ReadDir(dbDir)
	if err != nil {
		return 0, fmt.Errorf("spider2-snow metadata for %s: %w", dbID, err)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return 0, err
	}
	tmp := out + ".tmp"
	_ = os.Remove(tmp)
	db, err := sql.Open("sqlite3", tmp)
	if err != nil {
		return 0, err
	}
	n := 0
	fail := func(err error) (int, error) {
		_ = db.Close()
		_ = os.Remove(tmp)
		return 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		return fail(err)
	}
	for _, sch := range schemas {
		if !sch.IsDir() {
			continue
		}
		tables, err := readSnowDDL(filepath.Join(dbDir, sch.Name(), "DDL.csv"))
		if err != nil {
			return fail(err)
		}
		for _, t := range tables {
			meta, err := readSnowTableJSON(filepath.Join(dbDir, sch.Name(), t.name+".json"))
			if err != nil {
				return fail(err)
			}
			cols, types := t.cols, t.types
			if meta != nil && len(meta.ColumnNames) > 0 {
				cols, types = meta.ColumnNames, meta.ColumnTypes
			}
			if len(cols) == 0 {
				continue
			}
			name := sch.Name() + "." + t.name
			var defs []string
			for i, c := range cols {
				typ := "TEXT"
				if i < len(types) && strings.TrimSpace(types[i]) != "" {
					typ = strings.TrimSpace(types[i])
				}
				defs = append(defs, quoteSQLIdent(c)+" "+sqliteDeclType(typ))
			}
			if _, err := tx.Exec("CREATE TABLE " + quoteSQLIdent(name) + " (" + strings.Join(defs, ", ") + ")"); err != nil {
				return fail(fmt.Errorf("create %s: %w", name, err))
			}
			if meta != nil {
				ph := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
				for _, row := range meta.SampleRows {
					args := make([]any, len(cols))
					for i, c := range cols {
						args[i] = snowCell(row[c])
					}
					if _, err := tx.Exec("INSERT INTO "+quoteSQLIdent(name)+" VALUES ("+ph+")", args...); err != nil {
						return fail(fmt.Errorf("insert %s: %w", name, err))
					}
				}
			}
			n++
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	if err := db.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(tmp, out)
}

type snowDDLTable struct {
	name        string
	cols, types []string
}

// readSnowDDL lists the tables of one schema's DDL.csv with the columns of
// their CREATE TABLE statements.
func readSnowDDL(path string) ([]snowDDLTable, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	var out []snowDDLTable
	header := true
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if header {
			header = false
			continue
		}
		if len(rec) < 3 || strings.TrimSpace(rec[0]) == "" {
			continue
		}
		t := snowDDLTable{name: strings.TrimSpace(rec[0])}
		for _, line := range strings.Split(rec[2], "\n") {
			if m := snowDDLColumn.FindStringSubmatch(line); m != nil {
				t.cols = append(t.cols, m[1])
				t.types = append(t.types, m[2])
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// sqliteDeclType keeps a Snowflake type as the declared type, with its
// parentheses (NUMBER(38,0), VARCHAR(16777216)) dropped to stay simple.
func sqliteDeclType(t string) string {
	if i := strings.IndexByte(t, '('); i > 0 {
		t = t[:i]
	}
	t = strings.TrimSpace(t)
	if t == "" || strings.ContainsAny(t, "\"'") {
		return "TEXT"
	}
	return t
}

func snowCell(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return int64(x)
		}
		return x
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func quoteSQLIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// SnowTablesRead returns the tables (lower-cased) a query reads, found with
// SQLite's authorizer while the query is prepared against the sample copy.
// When the query does not prepare (it may be valid Snowflake SQL only), the
// tables are found by name in its text instead; fromText reports that.
func SnowTablesRead(sqlitePath, query string) (tables []string, fromText bool, err error) {
	conn, err := sqlite3.OpenFlags(sqlitePath, sqlite3.OPEN_READONLY)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	read := map[string]bool{}
	if err := conn.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, name3rd, _, _, _ string) sqlite3.AuthorizerReturnCode {
		if action == sqlite3.AUTH_READ && name3rd != "" && !strings.HasPrefix(strings.ToLower(name3rd), "sqlite_") {
			read[strings.ToLower(name3rd)] = true
		}
		return sqlite3.AUTH_OK
	}); err != nil {
		return nil, false, err
	}
	stmt, _, perr := conn.Prepare(query)
	if stmt != nil {
		stmt.Close()
	}
	if perr == nil {
		for t := range read {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		return tables, false, nil
	}
	// Fallback: every table of the database whose name appears in the text.
	_ = conn.SetAuthorizer(nil)
	all, err := snowTableNames(conn)
	if err != nil {
		return nil, true, err
	}
	lower := strings.ToLower(query)
	for _, t := range all {
		if containsName(lower, t) {
			tables = append(tables, t)
		}
	}
	sort.Strings(tables)
	return tables, true, nil
}

func snowTableNames(conn *sqlite3.Conn) ([]string, error) {
	stmt, _, err := conn.Prepare("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	var out []string
	for stmt.Step() {
		out = append(out, strings.ToLower(stmt.ColumnText(0)))
	}
	return out, stmt.Err()
}

// containsName reports whether name appears in text as a whole identifier.
func containsName(text, name string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		j += i
		before, after := j-1, j+len(name)
		okB := before < 0 || !isIdentByte(text[before])
		okA := after >= len(text) || !isIdentByte(text[after])
		if okB && okA {
			return true
		}
		i = j + 1
	}
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '.' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
