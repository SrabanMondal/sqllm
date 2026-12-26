package cli

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	"github.com/SrabanMondal/text2sql/internal/profile"
)

// Agent tool names.
const (
	toolSearchTables  = "search_tables"
	toolDescribeTable = "describe_table"
	toolSampleValues  = "sample_values"
	toolRunQuery      = "run_query"
	toolSubmitSQL     = "submit_sql"
)

// Agent tool limits.
const (
	agentSearchTop     = 10
	agentSampleLimit   = 20
	agentQueryRowCap   = 20
	agentCountRowCap   = 10000 // rows counted in shape/schema mode before giving "N+"
	agentQueryTimeout  = 15 * time.Second
	agentCellMaxRunes  = 100
	agentMaskedValue   = "[masked]"
	agentValueMaxRunes = 80
	agentToolResultCap = 8000 // runes; keeps one tool result from flooding the context
)

// agentTools returns the provider-neutral definitions of the agent's tools.
// resultChecks adds a line about result checks to submit_sql; withFolder adds
// the folder tools and says when to prefer them. The list is fixed for a run.
func agentTools(resultChecks, withFolder bool) []llm.ToolDefinition {
	tools := agentBaseTools(resultChecks)
	if withFolder {
		folderToolDescriptions(tools)
		tools = append(tools, agentFolderTools()...)
	}
	return tools
}

func agentBaseTools(resultChecks bool) []llm.ToolDefinition {
	submitDesc := "Submit the final SQL query that answers the question. It is run read-only; if it fails you get the error and can submit a corrected query. This is the only way to give your answer."
	if resultChecks {
		submitDesc = "Submit the final SQL query that answers the question. It is run read-only; if it fails you get the error and can submit a corrected query. A suspicious result (no rows, a NULL group, an all-NULL column) may come back for a re-check: fix the query, or submit the same query again if the result is correct. This is the only way to give your answer."
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	fn := func(name, desc string, params map[string]any) llm.ToolDefinition {
		return llm.ToolDefinition{Type: "function", Function: llm.ToolFunctionDefinition{Name: name, Description: desc, Parameters: params}}
	}
	return []llm.ToolDefinition{
		fn(toolSearchTables,
			"Search all tables of the database by meaning and by name. Returns the 10 best matching table names with a one-line description each, and marks tables whose schema is not in the context yet. Use it when a table the question needs seems to be missing.",
			obj(map[string]any{"query": str("What to look for, e.g. 'customer orders' or 'currency exchange rates'")}, "query")),
		fn(toolDescribeTable,
			"Show one table in full: every column with its type, keys, description and data profile (value lists, ranges, NULL shares), and its foreign keys.",
			obj(map[string]any{"table": str("Table name")}, "table")),
		fn(toolSampleValues,
			"List up to 20 distinct real values of one column with how many rows hold each, most frequent first. Use it to check how a value is written before filtering on it. Optional 'contains' keeps only values containing that text (case-insensitive).",
			obj(map[string]any{
				"table":    str("Table name"),
				"column":   str("Column name"),
				"contains": str("Optional text the value must contain, case-insensitive"),
			}, "table", "column")),
		fn(toolRunQuery,
			"Run one read-only SELECT (or WITH ... SELECT) query and see its result: column names, row count and the first 20 rows. Use it to check a join, a filter or an intermediate result.",
			obj(map[string]any{"sql": str("One read-only SQL query")}, "sql")),
		fn(toolSubmitSQL,
			submitDesc,
			obj(map[string]any{"sql": str("The final SQL query")}, "sql")),
	}
}

// agentEnv carries what the agent's tools need for one question.
type agentEnv struct {
	input    AskPipelineInput
	tables   []db.TableSchema
	byName   map[string]int // lower-cased table name -> index
	intentOf intentLookup
	privacy  string
	conn     *sql.DB
	dbType   string
	log      *slog.Logger

	inContext   map[string]bool // lower-cased names in the initial context
	described   map[string]bool // lower-cased names shown by describe_table
	maskedNames map[string]bool // lower-cased column names masked in any profile

	// checks is nil when result checks are off (AgentBudget.NoResultChecks);
	// checksOn is cleared by the loop once the budget nudge or finish is in
	// force, so submissions are then accepted without checks.
	checks   *resultChecks
	checksOn bool

	// folder is the schema folder, or nil when it is off.
	folder *agentFolder
}

func newAgentEnv(input AskPipelineInput, tables []db.TableSchema, initial []string, log *slog.Logger) *agentEnv {
	e := &agentEnv{
		input:       input,
		tables:      tables,
		byName:      make(map[string]int, len(tables)),
		intentOf:    intentsFromTables(tables),
		privacy:     agentPrivacy(input),
		conn:        input.TargetDB,
		dbType:      input.DBType,
		log:         log,
		inContext:   map[string]bool{},
		described:   map[string]bool{},
		maskedNames: map[string]bool{},
		checksOn:    true,
	}
	if !input.Agent.NoResultChecks {
		e.checks = newResultChecks()
	}
	for i, t := range tables {
		e.byName[strings.ToLower(strings.TrimSpace(t.TableName))] = i
		for _, c := range t.Columns {
			if c.Profile != nil && c.Profile.Masked {
				e.maskedNames[strings.ToLower(c.Name)] = true
			}
		}
	}
	for _, n := range initial {
		e.inContext[strings.ToLower(n)] = true
	}
	return e
}

// agentPrivacy resolves the privacy mode: the input's, else the runtime's,
// else samples. Unknown values fall back to the strictest mode, schema.
func agentPrivacy(input AskPipelineInput) string {
	p := strings.TrimSpace(input.Privacy)
	if p == "" && input.Runtime != nil {
		p = input.Runtime.Privacy
	}
	if p == "" {
		return db.PrivacySamples
	}
	mode, err := db.ParsePrivacy(p)
	if err != nil {
		return db.PrivacySchema
	}
	return mode
}

// toolOutcome is one tool call's result.
type toolOutcome struct {
	Content string
	IsError bool
	// FinalSQL is set when submit_sql succeeded: the loop ends with it.
	FinalSQL string
	// Summary is a short form of a successful result for step events, e.g.
	// "10 tables"; errors are summarised from Content.
	Summary string
}

// run executes one tool_use block. It never panics on bad input: every
// problem becomes an error result the model can read and correct.
func (e *agentEnv) run(b llm.ContentBlock) toolOutcome {
	var out toolOutcome
	switch b.Name {
	case toolSearchTables:
		out = e.searchTables(argString(b.Input, "query"))
	case toolDescribeTable:
		out = e.describeTable(argString(b.Input, "table"))
	case toolSampleValues:
		out = e.sampleValues(argString(b.Input, "table"), argString(b.Input, "column"), argString(b.Input, "contains"))
	case toolRunQuery:
		out = e.runQuery(argString(b.Input, "sql"))
	case toolSubmitSQL:
		out = e.submitSQL(argString(b.Input, "sql"))
	default:
		if e.folder != nil && isFolderTool(b.Name) {
			out = e.runFolderTool(b)
			if b.Name == toolRead || b.Name == toolGrep {
				return out // these keep to their own caps (bytes; matches and line length)
			}
			break
		}
		names := "search_tables, describe_table, sample_values, run_query, submit_sql"
		if e.folder != nil {
			names += ", ls, read, grep, search"
		}
		out = toolError("unknown tool %q; available tools: %s", b.Name, names)
	}
	out.Content = clipRunes(out.Content, agentToolResultCap)
	return out
}

func toolError(format string, args ...any) toolOutcome {
	return toolOutcome{Content: fmt.Sprintf(format, args...), IsError: true}
}

func argString(in map[string]any, key string) string {
	v, ok := in[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// ---------- search_tables ----------

func (e *agentEnv) searchTables(query string) toolOutcome {
	if query == "" {
		return toolError("search_tables needs a non-empty 'query'")
	}
	in := e.input
	in.Query = query
	order := rankTablesForQuestion(in, e.tables, e.log)
	if len(order) > agentSearchTop {
		order = order[:agentSearchTop]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Top %d of %d tables for %q:\n", len(order), len(e.tables), query)
	for _, i := range order {
		t := e.tables[i]
		b.WriteString("- ")
		b.WriteString(sqlName(e.dbType, t.TableName))
		if intent := strings.TrimSpace(t.Intent); intent != "" {
			b.WriteString(": ")
			b.WriteString(clipRunes(oneLine(intent), 120))
		}
		if !e.knows(t.TableName) {
			b.WriteString(" (not in context yet: call describe_table)")
		}
		b.WriteString("\n")
	}
	return toolOutcome{Content: b.String(), Summary: plural(len(order), "table")}
}

// plural writes "1 table", "3 tables".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func (e *agentEnv) knows(table string) bool {
	n := strings.ToLower(strings.TrimSpace(table))
	return e.inContext[n] || e.described[n]
}

// ---------- describe_table ----------

func (e *agentEnv) lookupTable(name string) (db.TableSchema, bool) {
	n := strings.ToLower(strings.Trim(strings.TrimSpace(name), "\"`[]"))
	i, ok := e.byName[n]
	if !ok {
		return db.TableSchema{}, false
	}
	return e.tables[i], true
}

func (e *agentEnv) unknownTable(name string) toolOutcome {
	return toolError("unknown table %q. Use search_tables to find the right name.", name)
}

func (e *agentEnv) describeTable(name string) toolOutcome {
	if name == "" {
		return toolError("describe_table needs a 'table'")
	}
	t, ok := e.lookupTable(name)
	if !ok {
		return e.unknownTable(name)
	}
	e.described[strings.ToLower(strings.TrimSpace(t.TableName))] = true
	opt := tableRenderOptions{Profiles: e.privacy != db.PrivacySchema, Privacy: e.privacy, DBType: e.dbType}
	return toolOutcome{Content: renderTableContext(t, e.intentOf, opt), Summary: t.TableName + ": " + plural(len(t.Columns), "column")}
}

// describedTables returns the lower-cased names shown by describe_table.
func (e *agentEnv) describedTables() []string {
	out := make([]string, 0, len(e.described))
	for n := range e.described {
		out = append(out, n)
	}
	return out
}

// ---------- sample_values ----------

func (e *agentEnv) lookupColumn(t db.TableSchema, name string) (db.ColumnData, bool) {
	n := strings.ToLower(strings.Trim(strings.TrimSpace(name), "\"`[]"))
	for _, c := range t.Columns {
		if strings.ToLower(c.Name) == n {
			return c, true
		}
	}
	return db.ColumnData{}, false
}

// columnMasked reports whether a column's values must stay hidden in samples
// mode: its profile says so, or its name looks personal.
func columnMasked(c db.ColumnData) bool {
	return (c.Profile != nil && c.Profile.Masked) || profile.PersonalName(c.Name)
}

func (e *agentEnv) sampleValues(table, column, contains string) toolOutcome {
	if table == "" || column == "" {
		return toolError("sample_values needs 'table' and 'column'")
	}
	t, ok := e.lookupTable(table)
	if !ok {
		return e.unknownTable(table)
	}
	c, ok := e.lookupColumn(t, column)
	if !ok {
		names := make([]string, 0, len(t.Columns))
		for _, col := range t.Columns {
			names = append(names, sqlName(e.dbType, col.Name))
		}
		return toolError("table %s has no column %q; its columns are: %s", t.TableName, column, strings.Join(names, ", "))
	}
	if e.conn == nil {
		return toolError("no database connection is available for sample_values")
	}

	reason := ""
	switch {
	case !db.ShowsValues(e.privacy):
		reason = fmt.Sprintf("privacy mode %q hides real values", e.privacy)
	case e.privacy == db.PrivacySamples && columnMasked(c):
		reason = "this column holds personal data, so its values are hidden"
	}
	if reason != "" {
		return e.countsOnly(t, c, contains, reason)
	}

	ctx, cancel := context.WithTimeout(e.input.ctx(), agentQueryTimeout)
	defer cancel()
	col := quoteIdent(c.Name)
	q := fmt.Sprintf("SELECT %s, COUNT(*) FROM %s", col, quoteIdent(t.TableName))
	var args []any
	if contains != "" {
		q += fmt.Sprintf(" WHERE LOWER(CAST(%s AS TEXT)) LIKE %s ESCAPE '\\'", col, e.placeholder(1))
		args = append(args, likePattern(contains))
	}
	q += fmt.Sprintf(" GROUP BY %s ORDER BY COUNT(*) DESC LIMIT %d", col, agentSampleLimit+1)
	rows, err := e.conn.QueryContext(ctx, q, args...)
	if err != nil {
		return toolError("sample_values failed: %v", err)
	}
	defer rows.Close()

	numeric := isNumericType(c.Type)
	var lines []string
	more := false
	for rows.Next() {
		var v any
		var n int64
		if err := rows.Scan(&v, &n); err != nil {
			return toolError("sample_values failed: %v", err)
		}
		if len(lines) >= agentSampleLimit {
			more = true
			break
		}
		val := "NULL"
		if v != nil {
			s := formatQueryValue(v)
			if e.privacy == db.PrivacySamples && profile.LooksPersonalValue(s) {
				val = agentMaskedValue
			} else {
				val = sampleLiteral(s, numeric)
			}
		}
		lines = append(lines, fmt.Sprintf("%s (%d)", val, n))
	}
	if err := rows.Err(); err != nil {
		return toolError("sample_values failed: %v", err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s.%s", sqlName(e.dbType, t.TableName), sqlName(e.dbType, c.Name))
	if contains != "" {
		fmt.Fprintf(&b, " values containing %q", contains)
	}
	switch {
	case len(lines) == 0:
		b.WriteString(": no matching values\n")
		return toolOutcome{Content: b.String(), Summary: "no matching values"}
	case more:
		fmt.Fprintf(&b, ": top %d distinct values by row count (more exist)\n", len(lines))
	default:
		fmt.Fprintf(&b, ": all %d distinct values, by row count\n", len(lines))
	}
	for _, l := range lines {
		b.WriteString(l)
		b.WriteString("\n")
	}
	sum := plural(len(lines), "value")
	if more {
		sum += " (more exist)"
	}
	return toolOutcome{Content: b.String(), Summary: sum}
}

// countsOnly answers sample_values without any value: rows, non-NULL rows,
// distinct values (and matches when contains is given).
func (e *agentEnv) countsOnly(t db.TableSchema, c db.ColumnData, contains, reason string) toolOutcome {
	ctx, cancel := context.WithTimeout(e.input.ctx(), agentQueryTimeout)
	defer cancel()
	col := quoteIdent(c.Name)
	q := fmt.Sprintf("SELECT COUNT(*), COUNT(%s), COUNT(DISTINCT %s) FROM %s", col, col, quoteIdent(t.TableName))
	var args []any
	if contains != "" {
		q = fmt.Sprintf("SELECT COUNT(*), COUNT(%s), COUNT(DISTINCT %s) FROM %s WHERE LOWER(CAST(%s AS TEXT)) LIKE %s ESCAPE '\\'",
			col, col, quoteIdent(t.TableName), col, e.placeholder(1))
		args = append(args, likePattern(contains))
	}
	var total, nonNull, distinct int64
	if err := e.conn.QueryRowContext(ctx, q, args...).Scan(&total, &nonNull, &distinct); err != nil {
		return toolError("sample_values failed: %v", err)
	}
	what := "rows"
	if contains != "" {
		what = fmt.Sprintf("rows whose value contains %q", contains)
	}
	return toolOutcome{Content: fmt.Sprintf("%s.%s: values not shown (%s). %s: %d, non-NULL: %d, distinct values: %d\n",
		t.TableName, c.Name, reason, what, total, nonNull, distinct),
		Summary: fmt.Sprintf("counts only: %s", plural(int(distinct), "distinct value"))}
}

// sampleLiteral writes a value as the SQL literal the model would type:
// numbers bare, text single-quoted; long text is clipped.
func sampleLiteral(v string, numeric bool) string {
	v = clipRunes(oneLine(v), agentValueMaxRunes)
	if numeric {
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			return v
		}
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

func (e *agentEnv) placeholder(n int) string {
	if e.dbType == "postgres" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// quoteIdent double-quotes an identifier (SQLite and PostgreSQL).
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// likePattern is a lower-cased "%text%" pattern with LIKE wildcards escaped
// by a backslash.
func likePattern(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(s))
	return "%" + s + "%"
}

// ---------- run_query ----------

func (e *agentEnv) runQuery(query string) toolOutcome {
	query = cleanSQL(query)
	if query == "" {
		return toolError("run_query needs 'sql'")
	}
	if err := isSafeQuery(query); err != nil {
		return toolError("%v", err)
	}
	if e.conn == nil {
		return toolError("no database connection is available for run_query")
	}
	ctx, cancel := context.WithTimeout(e.input.ctx(), agentQueryTimeout)
	defer cancel()
	rows, err := e.conn.QueryContext(ctx, query)
	if err != nil {
		return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
	}

	switch e.privacy {
	case db.PrivacySamples, db.PrivacySamplesUnmasked:
		return e.queryRows(rows, cols)
	default:
		return e.queryShape(rows, cols)
	}
}

// queryRows returns up to agentQueryRowCap rows; in samples mode values of
// personal-looking columns and personal-looking values are masked.
func (e *agentEnv) queryRows(rows *sql.Rows, cols []string) toolOutcome {
	maskCol := make([]bool, len(cols))
	if e.privacy == db.PrivacySamples {
		for i, c := range cols {
			maskCol[i] = profile.PersonalName(c) || e.maskedNames[strings.ToLower(c)]
		}
	}
	var out [][]string
	capped := false
	for rows.Next() {
		if len(out) >= agentQueryRowCap {
			capped = true
			break
		}
		vals, err := scanRow(rows, len(cols))
		if err != nil {
			return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			s := "NULL"
			if v != nil {
				s = clipRunes(oneLine(formatQueryValue(v)), agentCellMaxRunes)
				if e.privacy == db.PrivacySamples && (maskCol[i] || profile.LooksPersonalValue(s)) {
					s = agentMaskedValue
				}
			}
			row[i] = s
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "columns: %s\n", strings.Join(cols, " | "))
	sum := plural(len(out), "row")
	if capped {
		fmt.Fprintf(&b, "rows: more than %d (showing the first %d)\n", agentQueryRowCap, agentQueryRowCap)
		sum = fmt.Sprintf("more than %d rows", agentQueryRowCap)
	} else {
		fmt.Fprintf(&b, "rows: %d\n", len(out))
	}
	for _, r := range out {
		b.WriteString(strings.Join(r, " | "))
		b.WriteString("\n")
	}
	return toolOutcome{Content: b.String(), Summary: sum}
}

// queryShape returns no values: shape mode gives the row count and each
// column's NULL count; schema mode only the row count.
func (e *agentEnv) queryShape(rows *sql.Rows, cols []string) toolOutcome {
	nulls := make([]int64, len(cols))
	var n int64
	capped := false
	for rows.Next() {
		if n >= agentCountRowCap {
			capped = true
			break
		}
		vals, err := scanRow(rows, len(cols))
		if err != nil {
			return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
		}
		for i, v := range vals {
			if v == nil {
				nulls[i]++
			}
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return toolError("query failed: %s", queryErrorText(e.dbType, e.tables, err))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "columns: %s\n", strings.Join(cols, " | "))
	count := fmt.Sprint(n)
	sum := plural(int(n), "row") + " (values hidden)"
	if capped {
		count = fmt.Sprintf("more than %d (counted the first %d)", agentCountRowCap, agentCountRowCap)
		sum = fmt.Sprintf("more than %d rows (values hidden)", agentCountRowCap)
	}
	fmt.Fprintf(&b, "rows: %s\n", count)
	if e.privacy == db.PrivacyShape {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprintf("%s %d", c, nulls[i])
		}
		fmt.Fprintf(&b, "NULLs per column: %s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintf(&b, "(privacy mode %q: row values are not shown)\n", e.privacy)
	return toolOutcome{Content: b.String(), Summary: sum}
}

func scanRow(rows *sql.Rows, n int) ([]any, error) {
	vals := make([]any, n)
	ptrs := make([]any, n)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	return vals, nil
}

// ---------- submit_sql ----------

// submitSQL runs the final query read-only. An error goes back to the model;
// success ends the loop with this SQL.
func (e *agentEnv) submitSQL(query string) toolOutcome {
	query = cleanSQL(query)
	if query == "" {
		return toolError("submit_sql needs 'sql'")
	}
	if err := isSafeQuery(query); err != nil {
		return toolError("%v. Submit a single read-only SELECT query.", err)
	}
	if e.conn == nil {
		return toolError("no database connection is available to check the query")
	}
	ctx, cancel := context.WithTimeout(e.input.ctx(), agentQueryTimeout)
	defer cancel()
	rows, err := e.conn.QueryContext(ctx, query)
	if err != nil {
		return toolError("the query failed: %s. Fix it and call submit_sql again.", queryErrorText(e.dbType, e.tables, err))
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err == nil && e.checking() {
		return e.checkSubmission(query, rows, cols)
	}
	if err == nil {
		// Read one row so errors raised during execution surface here.
		if rows.Next() {
			_, err = scanRow(rows, len(cols))
		}
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		return toolError("the query failed: %s. Fix it and call submit_sql again.", queryErrorText(e.dbType, e.tables, err))
	}
	return toolOutcome{Content: "accepted", FinalSQL: query, Summary: "accepted"}
}

// checkSubmission reads up to agentCheckRowCap rows of a submitted query and
// runs the result checks. The same SQL submitted again after feedback is
// accepted at once; so is a result that passes.
func (e *agentEnv) checkSubmission(query string, rows *sql.Rows, cols []string) toolOutcome {
	norm := normalizeSQLForCompare(query)
	if e.checks.flagged[norm] {
		return toolOutcome{Content: "accepted", FinalSQL: query, Summary: "accepted (confirmed after check)"}
	}
	stats, err := scanResultStats(rows, cols)
	if err != nil {
		return toolError("the query failed: %s. Fix it and call submit_sql again.", queryErrorText(e.dbType, e.tables, err))
	}
	stats.grouped = groupByRe.MatchString(query)
	issues := stats.issues(e.privacy)
	if len(issues) == 0 {
		return toolOutcome{Content: "accepted", FinalSQL: query, Summary: "accepted"}
	}
	e.checks.rounds++
	e.checks.flagged[norm] = true
	e.checks.last = norm
	for _, is := range issues {
		e.checks.fired = append(e.checks.fired, is.name)
	}
	return checkFeedback(issues)
}
