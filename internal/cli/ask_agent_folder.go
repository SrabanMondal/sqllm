// Schema folder for the agent (PLAN.md "Direction: the schema as a codebase",
// slice F.2).
//
// When AgentBudget.Folder names a folder made by `sqllm compile`, the agent
// works on the schema the way a coding agent works on a repository. The
// folder sits on top of the normal agent: the routed start context and the
// tools search_tables, describe_table, sample_values, run_query and
// submit_sql all stay; the folder adds a map and four read-only tools.
//
// How the model is meant to use it:
//
//  1. Map. The folder's README.md (one line per area) is the first block of
//     the first message, before the routed tables and the question. It is the
//     same for every question on a database, so it stays in the cached prefix.
//  2. Area. When the routed tables are not enough, the model picks an area
//     from the map (or finds one with search or grep) and reads
//     <area>/_area.md: its tables, a one-line purpose each, and its joins.
//     ls <area> lists the table pages with row and column counts.
//  3. Table page. read <area>/<table>.md gives the columns, descriptions,
//     value profiles, foreign keys, similar tables (archive and staging
//     copies are named as such) and an example query. _joins.md holds join
//     paths, _glossary.md codes and terms.
//  4. Values and trial. sample_values checks how a value is written;
//     run_query tries a join or a filter.
//  5. Answer. submit_sql, with the Phase 3 result checks as before.
//
// Tools: ls(path), read(path, offset, limit), grep(pattern, path, literal,
// case_sensitive) and search(query). They read only, and only inside the
// folder root: "..", absolute paths and symlinks that leave the root are
// refused (the root is opened with os.OpenRoot). A folder compiled under a
// looser privacy mode than the run's is refused as a whole.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// Folder tool names.
const (
	toolLs     = "ls"
	toolRead   = "read"
	toolGrep   = "grep"
	toolSearch = "search"
)

// Folder tool limits.
const (
	folderLsCap         = 200   // entries listed by ls
	folderReadLines     = 200   // default read limit
	folderReadMaxLines  = 500   // largest read limit accepted
	folderReadByteCap   = 16000 // bytes of file text per read call
	folderGrepCap       = 50    // matches shown by grep
	folderGrepCountCap  = 10000 // matches counted before "more than"
	folderGrepLineRunes = 200   // runes of a matching line shown
	folderSearchTables  = 8     // table pages returned by search
	folderSearchFiles   = 4     // area and glossary files returned by search
	folderSnippetRunes  = 140
	folderHeadBytes     = 600 // bytes of a table page read for its ls hint
)

const folderMapHeader = "Schema folder map (README.md; open files with ls, read, grep and search):\n"

// agentFolderPrompt is added to the system prompt when the folder is on.
const agentFolderPrompt = `

The schema is also a folder of markdown, laid out like a code repository. Its map, README.md, is the first part of the first message: one line per area (tables linked by foreign keys; each area is a folder). Use it like a repository when the tables in the message are not enough:
- ls, read, grep and search work on the folder. Open an area with read <area>/_area.md, then a table page with read <area>/<table>.md. _joins.md has join paths, _glossary.md codes and terms.
- Some tables are archive, backup, staging or snapshot copies of others; a table page names them under "Similar tables". Prefer the original table unless the question asks for a copy.
- Then check values with sample_values, try the query with run_query, and answer with submit_sql.`

// privacyRank orders privacy modes from loosest (0) to strictest.
func privacyRank(mode string) int {
	switch mode {
	case db.PrivacySamplesUnmasked:
		return 0
	case db.PrivacySamples:
		return 1
	case db.PrivacyShape:
		return 2
	default:
		return 3 // schema, and anything unknown, is the strictest
	}
}

// agentFolder is an open schema folder for one question.
type agentFolder struct {
	dir      string
	root     *os.Root
	fsys     fs.FS
	manifest folder.Manifest
	// pageTable maps a lower-cased table page path to its table name.
	pageTable map[string]string
	// tablePage maps a lower-cased table name to its page path.
	tablePage map[string]string
	// Map is the root README.md as sent to the model.
	Map string
}

// openAgentFolder opens a compiled folder read-only and checks that it was
// compiled under a privacy mode at least as strict as privacy.
func openAgentFolder(dir, privacy string) (*agentFolder, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("no folder given")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open schema folder: %w", err)
	}
	f := &agentFolder{dir: dir, root: root, fsys: root.FS(), pageTable: map[string]string{}, tablePage: map[string]string{}}
	fail := func(err error) (*agentFolder, error) {
		_ = root.Close()
		return nil, err
	}
	data, err := fs.ReadFile(f.fsys, folder.ManifestPath)
	if err != nil {
		return fail(fmt.Errorf("schema folder %s has no %s (run 'sqllm compile' first): %w", dir, folder.ManifestPath, err))
	}
	if err := json.Unmarshal(data, &f.manifest); err != nil {
		return fail(fmt.Errorf("schema folder %s: read %s: %w", dir, folder.ManifestPath, err))
	}
	got, err := db.ParsePrivacy(f.manifest.Privacy)
	if err != nil {
		got = db.PrivacySamplesUnmasked // unknown: assume the loosest
	}
	want, err := db.ParsePrivacy(privacy)
	if err != nil {
		want = db.PrivacySchema
	}
	if privacyRank(got) < privacyRank(want) {
		return fail(fmt.Errorf("schema folder %s was compiled with privacy %q, which shows more than this run's %q; recompile it with 'sqllm compile --privacy %s'",
			dir, got, want, want))
	}
	for name, t := range f.manifest.Tables {
		if t.Path == "" {
			continue
		}
		f.pageTable[strings.ToLower(t.Path)] = name
		f.tablePage[strings.ToLower(name)] = t.Path
	}
	readme, err := fs.ReadFile(f.fsys, "README.md")
	if err != nil {
		return fail(fmt.Errorf("schema folder %s has no README.md: %w", dir, err))
	}
	f.Map = folderMapText(string(readme))
	return f, nil
}

// Close releases the folder root.
func (f *agentFolder) Close() {
	if f != nil && f.root != nil {
		_ = f.root.Close()
	}
}

// folderMapText is README.md without its one-line HTML comments and, when no
// notes were written, without the empty "## Notes" heading.
func folderMapText(s string) string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "<!--") && strings.HasSuffix(t, "-->") {
			continue
		}
		out = append(out, line)
	}
	text := strings.TrimSpace(strings.Join(out, "\n"))
	text = strings.TrimSpace(strings.TrimSuffix(text, "## Notes"))
	return text + "\n"
}

// agentFolderTools are the folder tools' definitions.
func agentFolderTools() []llm.ToolDefinition {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	boolean := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	fn := func(name, desc string, params map[string]any) llm.ToolDefinition {
		return llm.ToolDefinition{Type: "function", Function: llm.ToolFunctionDefinition{Name: name, Description: desc, Parameters: params}}
	}
	return []llm.ToolDefinition{
		fn(toolLs,
			"List one folder of the schema folder (default: the root): sub-folders and files, with row and column counts for table pages. Use it to see every table of an area.",
			obj(map[string]any{"path": str("Folder path relative to the root, e.g. 'schools'; empty for the root")})),
		fn(toolRead,
			"Read one file of the schema folder with line numbers, e.g. 'schools/_area.md' or 'schools/satscores.md'; 200 lines by default, use offset for more. Use it for area pages, _joins.md (join paths), _glossary.md (codes and terms), and table pages when you also want similar tables, an example query and notes.",
			obj(map[string]any{
				"path":   str("File path relative to the folder root"),
				"offset": num("First line to show, from 1 (default 1)"),
				"limit":  num("Number of lines to show (default 200, at most 500)"),
			}, "path")),
		fn(toolGrep,
			"Search the text of every .md file in the schema folder, or under 'path', for a regular expression (RE2) or, with literal=true, plain text. Case-insensitive unless case_sensitive=true. Returns path:line: text, at most 50 matches. Use it for an exact column name, code or term.",
			obj(map[string]any{
				"pattern":        str("Regular expression (RE2), or plain text with literal=true"),
				"path":           str("Optional folder or file to search in, relative to the root"),
				"literal":        boolean("Match the pattern as plain text"),
				"case_sensitive": boolean("Match letter case exactly"),
			}, "pattern")),
		fn(toolSearch,
			"Find the files of the schema folder most related to a description, by meaning and by name: table pages first, then area and glossary files, each with a one-line snippet. Use it when you do not know where something lives; search_tables gives the same table ranking as table names.",
			obj(map[string]any{"query": str("What to look for, e.g. 'SAT scores by school'")}, "query")),
	}
}

// folderToolDescriptions rewrites the descriptions of the old schema tools
// when the folder is on, so the model knows when to prefer which.
func folderToolDescriptions(tools []llm.ToolDefinition) {
	for i := range tools {
		switch tools[i].Function.Name {
		case toolSearchTables:
			tools[i].Function.Description += " It finds table names only; search also finds area and glossary files and returns their paths."
		case toolDescribeTable:
			tools[i].Function.Description += " Use it when you know the table name: it gives the facts of the table's page in the folder in compact form."
		}
	}
}

// isFolderTool reports whether name is one of the folder tools.
func isFolderTool(name string) bool {
	switch name {
	case toolLs, toolRead, toolGrep, toolSearch:
		return true
	}
	return false
}

// argInt reads an integer argument; JSON numbers arrive as float64.
func argInt(in map[string]any, key string) (int, bool) {
	v, ok := in[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}

// argBool reads a boolean argument; "true" as text counts.
func argBool(in map[string]any, key string) bool {
	switch v := in[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// runFolderTool runs one folder tool call.
func (e *agentEnv) runFolderTool(b llm.ContentBlock) toolOutcome {
	switch b.Name {
	case toolLs:
		return e.folderLs(argString(b.Input, "path"))
	case toolRead:
		off, _ := argInt(b.Input, "offset")
		lim, _ := argInt(b.Input, "limit")
		return e.folderRead(argString(b.Input, "path"), off, lim)
	case toolGrep:
		return e.folderGrep(argString(b.Input, "pattern"), argString(b.Input, "path"), argBool(b.Input, "literal"), argBool(b.Input, "case_sensitive"))
	case toolSearch:
		return e.folderSearch(argString(b.Input, "query"))
	}
	return toolError("unknown folder tool %q", b.Name)
}

var errFolderPath = errors.New("paths are relative to the schema folder root, e.g. 'schools/satscores.md'; '..' and absolute paths are not allowed")

// cleanFolderPath turns a model-given path into a clean fs.FS path ("." for
// the root), refusing "..", absolute paths and drive letters.
func cleanFolderPath(p string) (string, error) {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	p = strings.Trim(p, "`\"'")
	if p == "" || p == "." || p == "./" {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':') {
		return "", errFolderPath
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errFolderPath
		}
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) {
		return "", errFolderPath
	}
	return c, nil
}

// folderErr turns a file-system error into a message the model can act on.
func folderErr(p string, err error) toolOutcome {
	if errors.Is(err, fs.ErrNotExist) {
		return toolError("%s does not exist; use ls to see what is there", p)
	}
	return toolError("cannot open %s: %v", p, err)
}

// ---------- ls ----------

var (
	pageRowsRe = regexp.MustCompile(`([\d,]+) rows?\b`)
	pageColsRe = regexp.MustCompile(`(\d+) columns?\b`)
)

// fixedHints describes the folder's fixed files.
var fixedHints = map[string]string{
	"README.md":    "map of the areas",
	"_areas.md":    "every area and its tables",
	"_joins.md":    "foreign keys and join paths",
	"_glossary.md": "codes and terms",
	"_area.md":     "this area: tables and joins",
}

func (e *agentEnv) folderLs(p string) toolOutcome {
	f := e.folder
	clean, err := cleanFolderPath(p)
	if err != nil {
		return toolError("%v", err)
	}
	st, err := fs.Stat(f.fsys, clean)
	if err != nil {
		return folderErr(clean, err)
	}
	if !st.IsDir() {
		return toolError("%s is a file; use read to open it", clean)
	}
	entries, err := fs.ReadDir(f.fsys, clean)
	if err != nil {
		return folderErr(clean, err)
	}
	var shown []fs.DirEntry
	for _, d := range entries {
		if !strings.HasPrefix(d.Name(), ".") {
			shown = append(shown, d)
		}
	}
	sort.SliceStable(shown, func(a, b int) bool { return shown[a].Name() < shown[b].Name() })

	label := clean + "/"
	if clean == "." {
		label = "the root"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", label, countWord(len(shown), "entry", "entries"))
	for i, d := range shown {
		if i >= folderLsCap {
			fmt.Fprintf(&b, "+%d more\n", len(shown)-folderLsCap)
			break
		}
		full := d.Name()
		if clean != "." {
			full = clean + "/" + d.Name()
		}
		b.WriteString("- ")
		b.WriteString(d.Name())
		if d.IsDir() {
			b.WriteString("/")
		}
		if h := f.entryHint(full, d); h != "" {
			b.WriteString(": ")
			b.WriteString(h)
		}
		b.WriteString("\n")
	}
	shownLabel := clean + "/"
	if clean == "." {
		shownLabel = "/"
	}
	return toolOutcome{Content: b.String(), Summary: fmt.Sprintf("ls %s (%s)", shownLabel, countWord(len(shown), "entry", "entries"))}
}

// entryHint is a cheap one-line hint: table counts for folders, row and
// column counts for table pages, a fixed line for the fixed files.
func (f *agentFolder) entryHint(full string, d fs.DirEntry) string {
	if d.IsDir() {
		sub, err := fs.ReadDir(f.fsys, full)
		if err != nil {
			return ""
		}
		n := 0
		for _, s := range sub {
			if !s.IsDir() && strings.HasSuffix(s.Name(), ".md") && !strings.HasPrefix(s.Name(), "_") {
				n++
			}
		}
		return plural(n, "table page")
	}
	if h, ok := fixedHints[d.Name()]; ok {
		return h
	}
	if _, ok := f.pageTable[strings.ToLower(full)]; !ok {
		return ""
	}
	head := f.head(full)
	var parts []string
	if m := pageRowsRe.FindStringSubmatch(head); m != nil {
		parts = append(parts, m[1]+" rows")
	}
	if m := pageColsRe.FindStringSubmatch(head); m != nil {
		parts = append(parts, m[1]+" columns")
	}
	if len(parts) == 0 {
		return "table page"
	}
	return strings.Join(parts, ", ")
}

// head returns the start of a file's header line ("Area: ... · N rows · M
// columns"), or "".
func (f *agentFolder) head(p string) string {
	file, err := f.fsys.Open(p)
	if err != nil {
		return ""
	}
	defer file.Close()
	buf := make([]byte, folderHeadBytes)
	n, _ := file.Read(buf)
	for _, line := range strings.Split(string(buf[:n]), "\n") {
		if strings.HasPrefix(line, "Area:") {
			return line
		}
	}
	return ""
}

// ---------- read ----------

func (e *agentEnv) folderRead(p string, offset, limit int) toolOutcome {
	f := e.folder
	if strings.TrimSpace(p) == "" {
		return toolError("read needs a 'path', e.g. 'README.md' or 'schools/_area.md'")
	}
	clean, err := cleanFolderPath(p)
	if err != nil {
		return toolError("%v", err)
	}
	if st, err := fs.Stat(f.fsys, clean); err != nil {
		return folderErr(clean, err)
	} else if st.IsDir() {
		return toolError("%s is a folder; use ls to list it", clean)
	}
	data, err := fs.ReadFile(f.fsys, clean)
	if err != nil {
		return folderErr(clean, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		limit = folderReadLines
	}
	if limit > folderReadMaxLines {
		limit = folderReadMaxLines
	}
	total := len(lines)
	if total == 0 {
		return toolOutcome{Content: clean + ": empty file\n", Summary: "read " + clean + " (empty)"}
	}
	if offset > total {
		return toolError("%s has %s; offset %d is past the end", clean, plural(total, "line"), offset)
	}
	end := min(offset-1+limit, total)

	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)\n", clean, plural(total, "line"))
	bytes := 0
	last := offset - 1
	cut := false
	for i := offset - 1; i < end; i++ {
		line := fmt.Sprintf("%5d  %s\n", i+1, lines[i])
		if bytes+len(line) > folderReadByteCap && i > offset-1 {
			cut = true
			break
		}
		b.WriteString(line)
		bytes += len(line)
		last = i + 1
	}
	if last < total {
		reason := "more lines"
		if cut {
			reason = fmt.Sprintf("cut at about %d bytes", folderReadByteCap)
		}
		fmt.Fprintf(&b, "(showing lines %d-%d of %d, %s: read again with offset=%d)\n", offset, last, total, reason, last+1)
	}
	if t, ok := f.pageTable[strings.ToLower(clean)]; ok {
		e.described[strings.ToLower(strings.TrimSpace(t))] = true
	}
	return toolOutcome{Content: b.String(), Summary: fmt.Sprintf("read %s (%s)", clean, plural(last-offset+1, "line"))}
}

// ---------- grep ----------

func (e *agentEnv) folderGrep(pattern, p string, literal, caseSensitive bool) toolOutcome {
	f := e.folder
	if pattern == "" {
		return toolError("grep needs a 'pattern'")
	}
	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(pattern)
	}
	if !caseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return toolError("invalid regular expression %q: %v. Use literal=true to search for plain text.", pattern, err)
	}
	clean, err := cleanFolderPath(p)
	if err != nil {
		return toolError("%v", err)
	}
	if _, err := fs.Stat(f.fsys, clean); err != nil {
		return folderErr(clean, err)
	}

	var hits []string
	count := 0
	walkErr := fs.WalkDir(f.fsys, clean, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip it
		}
		name := d.Name()
		if d.IsDir() {
			if fp != clean && (strings.HasPrefix(name, ".") || name == "_removed") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".md") || count >= folderGrepCountCap {
			return nil
		}
		data, err := fs.ReadFile(f.fsys, fp)
		if err != nil {
			return nil
		}
		for i, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			if !re.MatchString(line) {
				continue
			}
			count++
			if len(hits) < folderGrepCap {
				hits = append(hits, fmt.Sprintf("%s:%d: %s", fp, i+1, clipRunes(strings.TrimSpace(line), folderGrepLineRunes)))
			}
			if count >= folderGrepCountCap {
				break
			}
		}
		return nil
	})
	if walkErr != nil {
		return folderErr(clean, walkErr)
	}
	if count == 0 {
		return toolOutcome{Content: fmt.Sprintf("no matches for %q\n", pattern), Summary: fmt.Sprintf("grep %q: no matches", pattern)}
	}
	var b strings.Builder
	total := strconv.Itoa(count)
	if count >= folderGrepCountCap {
		total = "more than " + total
	}
	fmt.Fprintf(&b, "%s matches for %q", total, pattern)
	if count > len(hits) {
		fmt.Fprintf(&b, " (showing the first %d; narrow the pattern or the path)", len(hits))
	}
	b.WriteString(":\n")
	for _, h := range hits {
		b.WriteString(h)
		b.WriteString("\n")
	}
	if count > len(hits) {
		fmt.Fprintf(&b, "+%d more\n", count-len(hits))
	}
	return toolOutcome{Content: b.String(), Summary: fmt.Sprintf("grep %q: %s", pattern, countWord(count, "match", "matches"))}
}

// countWord writes "1 entry", "3 entries".
func countWord(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ---------- search ----------

func (e *agentEnv) folderSearch(query string) toolOutcome {
	f := e.folder
	if query == "" {
		return toolError("search needs a non-empty 'query'")
	}
	in := e.input
	in.Query = query
	order := rankTablesForQuestion(in, e.tables, e.log)

	var b strings.Builder
	fmt.Fprintf(&b, "Table pages for %q:\n", query)
	nTables := 0
	for _, i := range order {
		if nTables >= folderSearchTables {
			break
		}
		t := e.tables[i]
		page, ok := f.tablePage[strings.ToLower(strings.TrimSpace(t.TableName))]
		if !ok {
			continue
		}
		snippet := strings.TrimSpace(t.Intent)
		if snippet == "" {
			snippet = fmt.Sprintf("table %s, %s", t.TableName, plural(len(t.Columns), "column"))
		}
		fmt.Fprintf(&b, "- %s: %s\n", page, clipRunes(oneLine(snippet), folderSnippetRunes))
		nTables++
	}

	hits := f.lexicalFileHits(query)
	if len(hits) > 0 {
		b.WriteString("Area and glossary files:\n")
		for _, h := range hits {
			fmt.Fprintf(&b, "- %s:%d: %s\n", h.path, h.line, clipRunes(strings.TrimSpace(h.text), folderSnippetRunes))
		}
	}
	return toolOutcome{Content: b.String(), Summary: fmt.Sprintf("search: %s, %s", plural(nTables, "table page"), plural(len(hits), "other file"))}
}

type fileHit struct {
	path  string
	line  int
	text  string
	score int
}

// lexicalFileHits scores the area pages, _areas.md and _glossary.md by their
// best line: the number of query words it holds. The best files come first.
func (f *agentFolder) lexicalFileHits(query string) []fileHit {
	terms := questionTerms(query)
	if len(terms) == 0 {
		return nil
	}
	files := []string{"_glossary.md", "_areas.md"}
	slugs := make([]string, 0, len(f.manifest.Areas))
	for s := range f.manifest.Areas {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, s := range slugs {
		files = append(files, s+"/_area.md")
	}
	var hits []fileHit
	for _, p := range files {
		data, err := fs.ReadFile(f.fsys, p)
		if err != nil {
			continue // single-table areas have no _area.md
		}
		best := fileHit{path: p}
		for i, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "<!--") {
				continue
			}
			toks := tokenSet(line)
			n := 0
			for t := range terms {
				if toks[t] {
					n++
				}
			}
			if n > best.score {
				best.score, best.line, best.text = n, i+1, line
			}
		}
		if best.score > 0 {
			hits = append(hits, best)
		}
	}
	sort.SliceStable(hits, func(a, b int) bool { return hits[a].score > hits[b].score })
	if len(hits) > folderSearchFiles {
		hits = hits[:folderSearchFiles]
	}
	return hits
}
