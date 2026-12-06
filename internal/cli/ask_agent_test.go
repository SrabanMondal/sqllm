package cli

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
)

// ---------- fakes and fixtures ----------

type agentTurn func(req llm.ConverseRequest) (*llm.ConverseResponse, error)

// scriptedChat answers Converse calls from a script, one entry per call,
// and keeps a copy of every request.
type scriptedChat struct {
	*fakeLLM
	script []agentTurn
	reqs   []llm.ConverseRequest
}

func newScriptedChat(turns ...agentTurn) *scriptedChat {
	return &scriptedChat{fakeLLM: &fakeLLM{}, script: turns}
}

func (s *scriptedChat) Converse(_ context.Context, req llm.ConverseRequest) (*llm.ConverseResponse, error) {
	cp := req
	cp.Messages = make([]llm.Message, len(req.Messages))
	for i, m := range req.Messages {
		cp.Messages[i] = llm.Message{Role: m.Role, Content: append([]llm.ContentBlock(nil), m.Content...)}
	}
	s.reqs = append(s.reqs, cp)
	i := len(s.reqs) - 1
	if i >= len(s.script) {
		return nil, fmt.Errorf("script exhausted at call %d", i+1)
	}
	return s.script[i](req)
}

func callTool(id, name string, input map[string]any) agentTurn {
	return func(llm.ConverseRequest) (*llm.ConverseResponse, error) {
		return &llm.ConverseResponse{
			Content:    []llm.ContentBlock{llm.TextBlock("checking"), llm.ToolUseBlock(id, name, input)},
			StopReason: llm.StopToolUse,
		}, nil
	}
}

func sayText(text string) agentTurn {
	return func(llm.ConverseRequest) (*llm.ConverseResponse, error) {
		return &llm.ConverseResponse{Content: []llm.ContentBlock{llm.TextBlock(text)}, StopReason: llm.StopEndTurn}, nil
	}
}

func submit(id, q string) agentTurn {
	return callTool(id, toolSubmitSQL, map[string]any{"sql": q})
}

func runQ(id, q string) agentTurn { return callTool(id, toolRunQuery, map[string]any{"sql": q}) }

// newAgentTarget makes a SQLite database with customers (personal columns)
// and 25 orders.
func newAgentTarget(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shop.db")
	w, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	stmts := []string{
		"CREATE TABLE customers (id INTEGER PRIMARY KEY, full_name TEXT, email TEXT, city TEXT)",
		"INSERT INTO customers VALUES (1, 'Ann Lee', 'ann@example.com', 'Paris'), (2, 'Bob Stone', 'bob@example.com', 'paris'), (3, 'Cy Woo', NULL, 'Lyon')",
		"CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER REFERENCES customers(id), amount REAL, status TEXT)",
	}
	for i := 1; i <= 25; i++ {
		status := "'Shipped'"
		if i%2 == 0 {
			status = "'pending'"
		}
		if i == 25 {
			status = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf("INSERT INTO orders VALUES (%d, %d, %g, %s)", i, i%3+1, float64(i)*1.5, status))
	}
	for _, s := range stmts {
		if _, err := w.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func agentStoreTables() []db.TableSchema {
	return []db.TableSchema{
		{TableName: "customers", Intent: "People who place orders", Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", PrimaryKey: true},
			{Name: "full_name", Type: "TEXT", Profile: &db.ColumnProfile{Privacy: db.PrivacySamples, SampledRows: 3, TableRows: 3, DistinctCount: 3, Masked: true}},
			{Name: "email", Type: "TEXT", Profile: &db.ColumnProfile{Privacy: db.PrivacySamples, SampledRows: 3, TableRows: 3, DistinctCount: 2, Masked: true}},
			{Name: "city", Type: "TEXT"},
		}},
		{TableName: "orders", Intent: "Orders with amount and status", Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", PrimaryKey: true},
			{Name: "customer_id", Type: "INTEGER", IsForeignKey: true, RefTable: "customers", RefColumn: "id"},
			{Name: "amount", Type: "REAL"},
			{Name: "status", Type: "TEXT", Profile: &db.ColumnProfile{Privacy: db.PrivacySamples, SampledRows: 25, TableRows: 25, DistinctCount: 2,
				TopValues: []db.ValueCount{{Value: "Shipped", Count: 13}, {Value: "pending", Count: 12}}}},
		}, ForeignKeys: []db.ForeignKey{{FromTable: "orders", FromColumn: "customer_id", ToTable: "customers", ToColumn: "id"}}},
	}
}

// agentInput builds a strategy input on an open read-only target.
func agentInput(t *testing.T, client llm.Client, privacy string) AskPipelineInput {
	t.Helper()
	target, err := openReadOnlyTarget("sqlite", newAgentTarget(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	return AskPipelineInput{
		Query:     "How many orders are shipped?",
		Store:     &memStore{tables: agentStoreTables()},
		AskClient: client,
		TargetDB:  target,
		DBType:    "sqlite",
		Privacy:   privacy,
		Trace:     &AskPipelineTrace{},
	}
}

func agentEnvFor(t *testing.T, privacy string) *agentEnv {
	in := agentInput(t, newScriptedChat(), privacy)
	return newAgentEnv(in, agentStoreTables(), nil, quietLog())
}

// checkAppendOnly asserts that each request extends the previous one and
// never ends with an assistant message.
func checkAppendOnly(t *testing.T, reqs []llm.ConverseRequest) {
	t.Helper()
	for i, r := range reqs {
		if len(r.Messages) == 0 || r.Messages[len(r.Messages)-1].Role != llm.RoleUser {
			t.Fatalf("request %d does not end with a user message", i+1)
		}
		if !r.Cache || r.System == "" || len(r.Tools) != 5 {
			t.Errorf("request %d: cache=%t system=%d chars tools=%d", i+1, r.Cache, len(r.System), len(r.Tools))
		}
		if i == 0 {
			continue
		}
		prev := reqs[i-1].Messages
		if len(r.Messages) <= len(prev) || !reflect.DeepEqual(r.Messages[:len(prev)], prev) {
			t.Fatalf("request %d does not extend request %d", i+1, i)
		}
	}
}

func lastMessage(r llm.ConverseRequest) llm.Message { return r.Messages[len(r.Messages)-1] }

// ---------- the loop ----------

func TestAgentDescribeThenSubmit(t *testing.T) {
	chat := newScriptedChat(
		callTool("t1", toolDescribeTable, map[string]any{"table": "CUSTOMERS"}),
		submit("t2", "SELECT COUNT(*) FROM orders WHERE status = 'Shipped'"),
	)
	in := agentInput(t, chat, "")
	in.ContextBudget = 1 // only the top table (orders) fits, so describe_table matters
	gen, err := agentStrategy{}.Generate(in, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if gen.SQL != "SELECT COUNT(*) FROM orders WHERE status = 'Shipped'" || gen.Iterations != 2 {
		t.Fatalf("gen = %+v", gen)
	}
	if strings.Join(gen.RetrievedTables, ",") != "customers,orders" || gen.ContextTokens <= 0 {
		t.Errorf("retrieved = %v, context tokens = %d", gen.RetrievedTables, gen.ContextTokens)
	}
	checkAppendOnly(t, chat.reqs)
	first := chat.reqs[0].Messages[0].Content[0].Text
	if !strings.Contains(first, "Question: How many orders are shipped?") || !strings.Contains(first, "-- Table:") {
		t.Errorf("first message = %q", first)
	}
	res := lastMessage(chat.reqs[1]).Content
	if len(res) != 1 || res[0].Type != llm.BlockToolResult || res[0].ToolUseID != "t1" || res[0].IsError ||
		!strings.Contains(res[0].Content, "-- Table: customers") || !strings.Contains(res[0].Content, "personal data, values hidden") {
		t.Errorf("describe result = %+v", res)
	}
	if n := len(in.Trace.Iterations); n != 2 || !in.Trace.Iterations[1].ProducedSQL {
		t.Errorf("trace = %+v", in.Trace.Iterations)
	}
}

func TestAgentSubmitErrorThenFix(t *testing.T) {
	chat := newScriptedChat(
		submit("s1", "SELECT nope FROM orders"),
		submit("s2", "SELECT COUNT(*) FROM orders"),
	)
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if gen.SQL != "SELECT COUNT(*) FROM orders" || gen.Iterations != 2 {
		t.Fatalf("gen = %+v", gen)
	}
	res := lastMessage(chat.reqs[1]).Content
	if len(res) != 1 || !res[0].IsError || res[0].ToolUseID != "s1" || !strings.Contains(res[0].Content, "nope") {
		t.Errorf("error result = %+v", res)
	}
	checkAppendOnly(t, chat.reqs)
}

// All tool results of one turn go back in one user message, a failed tool
// included.
func TestAgentAnswersEveryToolUseInOneMessage(t *testing.T) {
	two := func(llm.ConverseRequest) (*llm.ConverseResponse, error) {
		return &llm.ConverseResponse{Content: []llm.ContentBlock{
			llm.ToolUseBlock("a", toolDescribeTable, map[string]any{"table": "nosuch"}),
			llm.ToolUseBlock("b", toolSampleValues, map[string]any{"table": "orders", "column": "status"}),
		}, StopReason: llm.StopToolUse}, nil
	}
	chat := newScriptedChat(two, submit("c", "SELECT 1"))
	if _, err := (agentStrategy{}).Generate(agentInput(t, chat, ""), "m", quietLog()); err != nil {
		t.Fatal(err)
	}
	res := lastMessage(chat.reqs[1]).Content
	if len(res) != 2 || res[0].ToolUseID != "a" || !res[0].IsError || res[1].ToolUseID != "b" || res[1].IsError {
		t.Fatalf("results = %+v", res)
	}
}

func TestAgentNudgeAfterToolResultsAt80Percent(t *testing.T) {
	chat := newScriptedChat(
		runQ("q1", "SELECT 1"), runQ("q2", "SELECT 2"), runQ("q3", "SELECT 3"), runQ("q4", "SELECT 4"),
		submit("q5", "SELECT 5"),
	)
	in := agentInput(t, chat, "")
	in.Agent = AgentBudget{MaxTurns: 5}
	gen, err := agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != "SELECT 5" {
		t.Fatalf("gen = %+v, %v", gen, err)
	}
	checkAppendOnly(t, chat.reqs)
	for i := 1; i < 4; i++ {
		for _, b := range lastMessage(chat.reqs[i]).Content {
			if b.Type == llm.BlockText {
				t.Errorf("request %d nudged too early", i+1)
			}
		}
	}
	last := lastMessage(chat.reqs[4]).Content
	if len(last) != 2 || last[0].Type != llm.BlockToolResult || last[1].Type != llm.BlockText || last[1].Text != agentNudgeText {
		t.Fatalf("turn-5 message = %+v", last)
	}
}

func TestAgentEndsWithoutSubmitUsesSQLFromText(t *testing.T) {
	chat := newScriptedChat(sayText("Here it is:\n```sql\nSELECT id FROM orders\n```\nThis lists the ids."))
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || gen.SQL != "SELECT id FROM orders" || len(chat.reqs) != 1 {
		t.Fatalf("gen = %+v, %v, %d calls", gen, err, len(chat.reqs))
	}
}

func TestAgentEndsWithoutSQLMakesOneFinalCall(t *testing.T) {
	chat := newScriptedChat(sayText("I think I know."), submit("f", "SELECT COUNT(*) FROM orders"))
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || gen.SQL != "SELECT COUNT(*) FROM orders" {
		t.Fatalf("gen = %+v, %v", gen, err)
	}
	checkAppendOnly(t, chat.reqs)
	if m := lastMessage(chat.reqs[1]); len(m.Content) != 1 || m.Content[0].Text != agentFinalText {
		t.Fatalf("final request = %+v", m)
	}

	// No SQL in the final reply either: a clear error, after one extra call.
	chat = newScriptedChat(sayText("Hmm."), sayText("Still thinking."))
	_, err = agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err == nil || !strings.Contains(err.Error(), "no SQL") || len(chat.reqs) != 2 {
		t.Fatalf("err = %v, %d calls", err, len(chat.reqs))
	}
}

// When the turn budget runs out, the owed tool results go out with the final
// request in the same user message.
func TestAgentTurnBudgetFinalCall(t *testing.T) {
	chat := newScriptedChat(runQ("a", "SELECT 1"), runQ("b", "SELECT 2"), submit("c", "SELECT 3"))
	in := agentInput(t, chat, "")
	in.Agent = AgentBudget{MaxTurns: 2}
	gen, err := agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != "SELECT 3" || gen.Iterations != 3 {
		t.Fatalf("gen = %+v, %v", gen, err)
	}
	checkAppendOnly(t, chat.reqs)
	last := lastMessage(chat.reqs[2]).Content
	if last[0].Type != llm.BlockToolResult || last[0].ToolUseID != "b" || last[len(last)-1].Text != agentFinalText {
		t.Fatalf("final message = %+v", last)
	}
}

func TestAgentRetriesTransientErrors(t *testing.T) {
	old := agentRetryDelay
	agentRetryDelay = time.Millisecond
	defer func() { agentRetryDelay = old }()
	failOnce := func(llm.ConverseRequest) (*llm.ConverseResponse, error) {
		return nil, fmt.Errorf("anthropic: HTTP 529: overloaded")
	}
	chat := newScriptedChat(failOnce, submit("a", "SELECT 1"))
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || gen.SQL != "SELECT 1" || gen.Iterations != 1 {
		t.Fatalf("gen = %+v, %v", gen, err)
	}
}

func TestRunAskPipelineAgentMode(t *testing.T) {
	path := newAgentTarget(t)
	chat := newScriptedChat(submit("a", "SELECT COUNT(*) FROM orders"))
	res, err := RunAskPipeline(AskPipelineInput{
		Query:           "How many orders?",
		Runtime:         &runtimecfg.Runtime{DatabaseURL: path},
		Store:           &memStore{tables: agentStoreTables()},
		AskClient:       chat,
		EnableExecution: true,
		Mode:            AskModeAgent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalSQL != "SELECT COUNT(*) FROM orders" || res.ExecutionResult == nil || res.ExecutionResult.Rows[0][0] != "25" {
		t.Fatalf("result = %+v", res)
	}
	if s, err := lookupStrategy(AskModeAgent); err != nil || s.Name() != AskModeAgent {
		t.Fatalf("registry: %v, %v", s, err)
	}
}

func TestSQLFromText(t *testing.T) {
	cases := map[string]string{
		"SELECT 1":                             "SELECT 1",
		"```sql\nSELECT a FROM t\n```":         "SELECT a FROM t",
		"The answer is SELECT a FROM t; done":  "SELECT a FROM t",
		"I need more information.":             "",
		"DELETE FROM t":                        "",
		"with x as (select 1) select * from x": "with x as (select 1) select * from x",
	}
	for in, want := range cases {
		if got := sqlFromText(in); got != want {
			t.Errorf("sqlFromText(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---------- tools ----------

func TestSearchTablesMarksTablesNotInContext(t *testing.T) {
	in := agentInput(t, newScriptedChat(), "")
	e := newAgentEnv(in, agentStoreTables(), []string{"orders"}, quietLog())
	out := e.searchTables("customer email")
	if out.IsError || !strings.Contains(out.Content, "- customers: People who place orders (not in context yet") {
		t.Fatalf("search = %q", out.Content)
	}
	if strings.Contains(out.Content, "- orders: Orders with amount and status (not in context") {
		t.Errorf("orders is in context: %q", out.Content)
	}
	if !e.searchTables("").IsError {
		t.Error("empty query should fail")
	}
}

func TestSampleValuesPrivacy(t *testing.T) {
	e := agentEnvFor(t, db.PrivacySamples)
	out := e.sampleValues("orders", "status", "")
	if out.IsError || !strings.Contains(out.Content, "'Shipped' (12)") || !strings.Contains(out.Content, "'pending' (12)") || !strings.Contains(out.Content, "NULL (1)") {
		t.Fatalf("status values = %q", out.Content)
	}
	out = e.sampleValues("customers", "city", "PAR")
	if !strings.Contains(out.Content, "'Paris' (1)") || !strings.Contains(out.Content, "'paris' (1)") || strings.Contains(out.Content, "Lyon") {
		t.Fatalf("contains filter = %q", out.Content)
	}
	// Masked by profile and by name: counts only.
	for _, col := range []string{"email", "full_name"} {
		out = e.sampleValues("customers", col, "")
		if out.IsError || strings.Contains(out.Content, "@") || strings.Contains(out.Content, "Ann") || !strings.Contains(out.Content, "personal data") {
			t.Fatalf("%s = %q", col, out.Content)
		}
	}
	if out := e.sampleValues("customers", "email", ""); !strings.Contains(out.Content, "rows: 3, non-NULL: 2, distinct values: 2") {
		t.Errorf("email counts = %q", out.Content)
	}
	if out := e.sampleValues("customers", "nope", ""); !out.IsError || !strings.Contains(out.Content, "city") {
		t.Errorf("unknown column = %+v", out)
	}

	shape := agentEnvFor(t, db.PrivacyShape)
	out = shape.sampleValues("orders", "status", "")
	if out.IsError || strings.Contains(out.Content, "Shipped") || !strings.Contains(out.Content, "distinct values: 2") {
		t.Fatalf("shape = %q", out.Content)
	}

	open := agentEnvFor(t, db.PrivacySamplesUnmasked)
	if out := open.sampleValues("customers", "email", ""); !strings.Contains(out.Content, "'ann@example.com' (1)") {
		t.Fatalf("unmasked = %q", out.Content)
	}
}

func TestRunQueryCapsRowsAndRefusesWrites(t *testing.T) {
	e := agentEnvFor(t, db.PrivacySamples)
	out := e.runQuery("SELECT id, status FROM orders ORDER BY id")
	if out.IsError || !strings.Contains(out.Content, "columns: id | status") || !strings.Contains(out.Content, "rows: more than 20") {
		t.Fatalf("capped = %q", out.Content)
	}
	if n := strings.Count(out.Content, "\n"); n != 22 {
		t.Errorf("lines = %d, want 2 header lines + 20 rows", n)
	}
	if out := e.runQuery("SELECT COUNT(*) FROM orders"); !strings.Contains(out.Content, "rows: 1\n25\n") {
		t.Errorf("count = %q", out.Content)
	}
	for _, q := range []string{"DELETE FROM orders", "UPDATE orders SET status = 'x'", "SELECT 1; DROP TABLE orders"} {
		if out := e.runQuery(q); !out.IsError {
			t.Errorf("%q was not refused: %q", q, out.Content)
		}
	}
	if out := e.runQuery("SELECT nope FROM orders"); !out.IsError {
		t.Errorf("bad column should be an error")
	}
}

func TestRunQueryPrivacy(t *testing.T) {
	e := agentEnvFor(t, db.PrivacySamples)
	out := e.runQuery("SELECT id, email, email AS contact, city FROM customers ORDER BY id")
	if strings.Contains(out.Content, "@") || !strings.Contains(out.Content, "1 | [masked] | [masked] | Paris") || !strings.Contains(out.Content, "3 | NULL | NULL | Lyon") {
		t.Fatalf("samples = %q", out.Content)
	}

	shape := agentEnvFor(t, db.PrivacyShape)
	out = shape.runQuery("SELECT email, city FROM customers")
	if strings.Contains(out.Content, "Paris") || !strings.Contains(out.Content, "rows: 3") || !strings.Contains(out.Content, "email 1, city 0") {
		t.Fatalf("shape = %q", out.Content)
	}

	schema := agentEnvFor(t, db.PrivacySchema)
	out = schema.runQuery("SELECT email, city FROM customers")
	if strings.Contains(out.Content, "Paris") || strings.Contains(out.Content, "NULLs") || !strings.Contains(out.Content, "rows: 3") {
		t.Fatalf("schema = %q", out.Content)
	}
}
