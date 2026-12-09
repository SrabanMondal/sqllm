package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// compileFixtureFolder compiles the agent fixture tables (customers, orders)
// into a temp folder under the given privacy mode.
func compileFixtureFolder(t *testing.T, privacy string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shop.folder")
	if _, err := folder.Compile(context.Background(), &memStore{tables: agentStoreTables()}, &folder.DirFS{Root: dir},
		folder.Options{Database: "shop", Privacy: privacy}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fixturePages returns the page path of each fixture table and the area slug.
func fixturePages(t *testing.T, dir string) (orders, customers, area string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, folder.ManifestPath))
	if err != nil {
		t.Fatal(err)
	}
	var m folder.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	orders, customers = m.Tables["orders"].Path, m.Tables["customers"].Path
	if orders == "" || customers == "" || path.Dir(orders) != path.Dir(customers) {
		t.Fatalf("unexpected fixture layout: %+v", m.Tables)
	}
	return orders, customers, path.Dir(orders)
}

// folderEnv is an agent env with the fixture folder open.
func folderEnv(t *testing.T, dir string) *agentEnv {
	t.Helper()
	e := agentEnvFor(t, db.PrivacySamples)
	f, err := openAgentFolder(dir, db.PrivacySamples)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	e.folder = f
	return e
}

func callFolder(e *agentEnv, name string, input map[string]any) toolOutcome {
	return e.run(llm.ToolUseBlock("x", name, input))
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ---------- the tools ----------

func TestFolderPathConfinement(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	outside := filepath.Join(filepath.Dir(dir), "secret.md")
	writeFile(t, outside, "TOPSECRET line\n")
	e := folderEnv(t, dir)

	for _, p := range []string{"../secret.md", "a/../../secret.md", "/etc/passwd", `C:\Windows\win.ini`, "C:/x.md", `..\secret.md`, outside} {
		out := callFolder(e, toolRead, map[string]any{"path": p})
		if !out.IsError || strings.Contains(out.Content, "TOPSECRET") {
			t.Errorf("read %q: %+v", p, out)
		}
		if out := callFolder(e, toolLs, map[string]any{"path": p}); !out.IsError {
			t.Errorf("ls %q should fail: %+v", p, out)
		}
		if out := callFolder(e, toolGrep, map[string]any{"pattern": "x", "path": p}); !out.IsError {
			t.Errorf("grep %q should fail: %+v", p, out)
		}
	}
	for _, p := range []string{"README.md", "./README.md", `.\README.md`} {
		if out := callFolder(e, toolRead, map[string]any{"path": p}); out.IsError || !strings.Contains(out.Content, "# shop") {
			t.Errorf("read %q: %+v", p, out)
		}
	}

	// A link that points out of the root is refused by read and skipped by
	// grep: a directory symlink, or on Windows without the symlink privilege
	// a directory junction.
	link := filepath.Join(dir, "evil")
	if err := os.Symlink(filepath.Dir(outside), link); err != nil {
		if runtime.GOOS != "windows" || exec.Command("cmd", "/c", "mklink", "/J", link, filepath.Dir(outside)).Run() != nil {
			t.Logf("no symlink or junction possible here (%v); skipping the link part", err)
			return
		}
	}
	if _, err := os.ReadFile(filepath.Join(link, "secret.md")); err != nil {
		t.Fatalf("the link itself does not work: %v", err)
	}
	if out := callFolder(e, toolRead, map[string]any{"path": "evil/secret.md"}); !out.IsError || strings.Contains(out.Content, "TOPSECRET") {
		t.Errorf("read through a link leaving the root: %+v", out)
	}
	if out := callFolder(e, toolLs, map[string]any{"path": "evil"}); !out.IsError || strings.Contains(out.Content, "secret.md") {
		t.Errorf("ls through a link leaving the root: %+v", out)
	}
	if out := callFolder(e, toolGrep, map[string]any{"pattern": "TOPSECRET"}); strings.Contains(out.Content, "TOPSECRET line") {
		t.Errorf("grep followed a symlink out of the root: %+v", out)
	}
}

func TestFolderReadLineNumbersAndCaps(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	var big strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&big, "row %d\n", i)
	}
	writeFile(t, filepath.Join(dir, "big.md"), big.String())
	writeFile(t, filepath.Join(dir, "wide.md"), strings.Repeat(strings.Repeat("w", 1000)+"\n", 100))
	e := folderEnv(t, dir)

	out := callFolder(e, toolRead, map[string]any{"path": "big.md"})
	if out.IsError || !strings.HasPrefix(out.Content, "big.md (1000 lines)\n    1  row 1\n") ||
		!strings.Contains(out.Content, "  200  row 200\n") || strings.Contains(out.Content, "row 201\n") ||
		!strings.Contains(out.Content, "showing lines 1-200 of 1000") || !strings.Contains(out.Content, "offset=201") {
		t.Errorf("default read = %q", out.Content[:min(len(out.Content), 300)])
	}
	if out.Summary != "read big.md (200 lines)" {
		t.Errorf("summary = %q", out.Summary)
	}

	out = callFolder(e, toolRead, map[string]any{"path": "big.md", "offset": float64(995), "limit": float64(10)})
	if out.IsError || !strings.Contains(out.Content, "  995  row 995\n") || !strings.Contains(out.Content, " 1000  row 1000\n") || strings.Contains(out.Content, "showing") {
		t.Errorf("tail read = %q", out.Content)
	}
	if out := callFolder(e, toolRead, map[string]any{"path": "big.md", "offset": 2000}); !out.IsError {
		t.Errorf("offset past the end should fail: %+v", out)
	}
	out = callFolder(e, toolRead, map[string]any{"path": "big.md", "limit": 9999})
	if !strings.Contains(out.Content, "showing lines 1-500 of 1000") {
		t.Errorf("limit should cap at %d lines: %q", folderReadMaxLines, out.Content[len(out.Content)-120:])
	}

	out = callFolder(e, toolRead, map[string]any{"path": "wide.md"})
	if len(out.Content) > folderReadByteCap+400 || !strings.Contains(out.Content, "cut at about") {
		t.Errorf("byte cap: %d bytes, tail %q", len(out.Content), out.Content[len(out.Content)-120:])
	}

	if out := callFolder(e, toolRead, map[string]any{"path": "nope.md"}); !out.IsError || !strings.Contains(out.Content, "does not exist") {
		t.Errorf("missing file: %+v", out)
	}
	orders, _, area := fixturePages(t, dir)
	if out := callFolder(e, toolRead, map[string]any{"path": area}); !out.IsError || !strings.Contains(out.Content, "use ls") {
		t.Errorf("reading a folder: %+v", out)
	}
	// Reading a table page counts the table as seen.
	callFolder(e, toolRead, map[string]any{"path": orders})
	if !e.described["orders"] {
		t.Errorf("reading %s should mark orders as described", orders)
	}
}

func TestFolderLs(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	orders, _, area := fixturePages(t, dir)
	for i := 0; i < 250; i++ {
		writeFile(t, filepath.Join(dir, "many", fmt.Sprintf("f%03d.md", i)), "x\n")
	}
	e := folderEnv(t, dir)

	out := callFolder(e, toolLs, map[string]any{})
	if out.IsError || !strings.Contains(out.Content, "- README.md: map of the areas") || !strings.Contains(out.Content, "- "+area+"/: 2 table pages") ||
		strings.Contains(out.Content, folder.ManifestPath) {
		t.Errorf("root ls = %q", out.Content)
	}
	out = callFolder(e, toolLs, map[string]any{"path": area})
	if out.IsError || !strings.Contains(out.Content, "- "+path.Base(orders)+": 25 rows, 4 columns") {
		t.Errorf("area ls = %q", out.Content)
	}
	if out.Summary != "ls "+area+"/ (3 entries)" {
		t.Errorf("summary = %q", out.Summary)
	}
	out = callFolder(e, toolLs, map[string]any{"path": "many"})
	if !strings.Contains(out.Content, "+50 more") || strings.Count(out.Content, "\n- ") != folderLsCap {
		t.Errorf("ls cap: %d entries shown, tail %q", strings.Count(out.Content, "\n- "), out.Content[len(out.Content)-40:])
	}
	if out := callFolder(e, toolLs, map[string]any{"path": "README.md"}); !out.IsError || !strings.Contains(out.Content, "use read") {
		t.Errorf("ls of a file: %+v", out)
	}
}

func TestFolderGrep(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	orders, _, _ := fixturePages(t, dir)
	e := folderEnv(t, dir)

	out := callFolder(e, toolGrep, map[string]any{"pattern": `customer_\w+`})
	if out.IsError || !strings.Contains(out.Content, orders+":") {
		t.Errorf("regex grep = %q", out.Content)
	}
	for _, line := range strings.Split(strings.TrimSpace(out.Content), "\n")[1:] {
		if parts := strings.SplitN(line, ":", 3); len(parts) != 3 || !strings.HasSuffix(parts[0], ".md") {
			t.Errorf("grep line not path:line: text: %q", line)
		}
	}
	// Case-insensitive by default, exact with case_sensitive.
	if out := callFolder(e, toolGrep, map[string]any{"pattern": "CUSTOMER_ID"}); out.IsError || !strings.Contains(out.Content, "customer_id") {
		t.Errorf("case-insensitive grep = %q", out.Content)
	}
	if out := callFolder(e, toolGrep, map[string]any{"pattern": "CUSTOMER_ID", "case_sensitive": true}); !strings.Contains(out.Content, "no matches") {
		t.Errorf("case-sensitive grep = %q", out.Content)
	}
	// Literal text with regex characters.
	if out := callFolder(e, toolGrep, map[string]any{"pattern": "(Shipped"}); !out.IsError || !strings.Contains(out.Content, "literal=true") {
		t.Errorf("bad regex: %+v", out)
	}
	writeFile(t, filepath.Join(dir, "notes", "a.md"), "price (USD) is net\nprice USD\n")
	out = callFolder(e, toolGrep, map[string]any{"pattern": "(USD)", "literal": true, "path": "notes"})
	if out.IsError || !strings.Contains(out.Content, "notes/a.md:1: price (USD) is net") || strings.Contains(out.Content, "a.md:2") {
		t.Errorf("literal grep = %q", out.Content)
	}
	// Match cap and line length cap.
	writeFile(t, filepath.Join(dir, "many.md"), strings.Repeat("needle "+strings.Repeat("y", 400)+"\n", 120))
	out = callFolder(e, toolGrep, map[string]any{"pattern": "needle", "path": "many.md"})
	if !strings.HasPrefix(out.Content, "120 matches") || strings.Count(out.Content, "many.md:") != folderGrepCap || !strings.Contains(out.Content, "+70 more") {
		t.Errorf("grep cap: %q", out.Content[:200])
	}
	for _, line := range strings.Split(out.Content, "\n") {
		if len([]rune(line)) > folderGrepLineRunes+40 {
			t.Fatalf("grep line too long: %d runes", len([]rune(line)))
		}
	}
	if out.Summary != `grep "needle": 120 matches` {
		t.Errorf("summary = %q", out.Summary)
	}
}

func TestFolderSearchRanking(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	orders, customers, area := fixturePages(t, dir)
	e := folderEnv(t, dir)

	out := callFolder(e, toolSearch, map[string]any{"query": "order amount and status"})
	if out.IsError {
		t.Fatal(out.Content)
	}
	lines := strings.Split(out.Content, "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[1], "- "+orders+": Orders with amount and status") || !strings.HasPrefix(lines[2], "- "+customers+":") {
		t.Errorf("search = %q", out.Content)
	}
	if !strings.Contains(out.Content, "Area and glossary files:") || !strings.Contains(out.Content, area+"/_area.md:") {
		t.Errorf("search should list the area page: %q", out.Content)
	}
	if !strings.HasPrefix(out.Summary, "search: 2 table pages, ") || !strings.Contains(out.Summary, "other file") {
		t.Errorf("summary = %q", out.Summary)
	}
	out = callFolder(e, toolSearch, map[string]any{"query": "people who place orders"})
	if lines := strings.Split(out.Content, "\n"); !strings.HasPrefix(lines[1], "- "+customers) {
		t.Errorf("search for customers = %q", out.Content)
	}
	if out := callFolder(e, toolSearch, map[string]any{"query": ""}); !out.IsError {
		t.Error("empty search should fail")
	}
}

func TestFolderPrivacyMismatchRefused(t *testing.T) {
	loose := compileFixtureFolder(t, db.PrivacySamples)
	if _, err := openAgentFolder(loose, db.PrivacyShape); err == nil || !strings.Contains(err.Error(), "sqllm compile --privacy shape") {
		t.Errorf("samples folder under a shape run: %v", err)
	}
	if _, err := openAgentFolder(loose, db.PrivacySchema); err == nil {
		t.Error("samples folder under a schema run should be refused")
	}
	if f, err := openAgentFolder(loose, db.PrivacySamplesUnmasked); err != nil {
		t.Errorf("a stricter folder is fine: %v", err)
	} else {
		f.Close()
	}
	strict := compileFixtureFolder(t, db.PrivacySchema)
	if f, err := openAgentFolder(strict, db.PrivacySamples); err != nil {
		t.Errorf("schema folder under a samples run: %v", err)
	} else {
		f.Close()
	}
	if _, err := openAgentFolder(t.TempDir(), db.PrivacySamples); err == nil || !strings.Contains(err.Error(), "sqllm compile") {
		t.Errorf("a folder without a manifest: %v", err)
	}

	// The agent refuses before any model call.
	chat := newScriptedChat(submit("t1", "SELECT 1"))
	in := agentInput(t, chat, db.PrivacyShape)
	in.Agent.Folder = loose
	if _, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog()); err == nil || !strings.Contains(err.Error(), "privacy") {
		t.Errorf("Generate with a looser folder: %v", err)
	}
	if len(chat.reqs) != 0 {
		t.Errorf("no model call expected, got %d", len(chat.reqs))
	}
}

// ---------- the agent with the folder ----------

func toolNames(tools []llm.ToolDefinition) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Function.Name
	}
	return out
}

func TestAgentStartContextWithFolder(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	q := "SELECT COUNT(*) FROM orders"

	// Off: one block, the routed context and the question, as before.
	off := newScriptedChat(submit("t1", q))
	inOff := agentInput(t, off, "")
	if _, err := (agentStrategy{}).Generate(inOff, "claude-haiku-5-5", quietLog()); err != nil {
		t.Fatal(err)
	}
	rc, err := buildRoutedContext(inOff, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	want := rc.Text + "\nQuestion: " + inOff.Query
	first := off.reqs[0].Messages[0]
	if len(first.Content) != 1 || first.Content[0].Text != want {
		t.Fatalf("folder off: first message changed: %+v", first.Content)
	}
	if off.reqs[0].System != agentSystemPrompt("sqlite") || !reflect.DeepEqual(off.reqs[0].Tools, agentBaseTools(true)) {
		t.Error("folder off: system prompt or tools changed")
	}

	// On: the map first, as its own block, then the same routed block.
	on := newScriptedChat(callTool("t1", toolLs, map[string]any{}), submit("t2", q))
	inOn := agentInput(t, on, "")
	inOn.Agent.Folder = dir
	var ctxEvent AskContextEvent
	inOn.OnEvent = func(e AskEvent) {
		if c, ok := e.(AskContextEvent); ok {
			ctxEvent = c
		}
	}
	gen, err := (agentStrategy{}).Generate(inOn, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	first = on.reqs[0].Messages[0]
	if len(first.Content) != 2 || !strings.HasPrefix(first.Content[0].Text, folderMapHeader+"# shop\n") ||
		strings.Contains(first.Content[0].Text, "<!--") || strings.Contains(first.Content[0].Text, "Question:") || first.Content[1].Text != want {
		t.Fatalf("folder on: first message = %+v", first.Content)
	}
	if !strings.HasSuffix(on.reqs[0].System, agentFolderPrompt) {
		t.Error("folder on: system prompt lacks the folder part")
	}
	names := toolNames(on.reqs[0].Tools)
	if strings.Join(names, ",") != "search_tables,describe_table,sample_values,run_query,submit_sql,ls,read,grep,search" {
		t.Errorf("tools = %v", names)
	}
	if !reflect.DeepEqual(on.reqs[0].Tools, on.reqs[1].Tools) || on.reqs[0].System != on.reqs[1].System {
		t.Error("tools or system prompt changed between turns")
	}
	mapTok := estimateTokens(first.Content[0].Text) - estimateTokens(folderMapHeader)
	if gen.ContextTokens <= rc.Tokens || ctxEvent.Tokens != gen.ContextTokens || mapTok <= 0 {
		t.Errorf("context tokens: gen %d, event %d, routed %d", gen.ContextTokens, ctxEvent.Tokens, rc.Tokens)
	}
}

// Folder-first: the map and the question only, no routed tables, the
// folder-first system prompt, and no folder means an error.
func TestAgentFolderFirstStartContext(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	q := "SELECT COUNT(*) FROM orders"
	chat := newScriptedChat(callTool("t1", toolRead, map[string]any{"path": "README.md"}), submit("t2", q))
	in := agentInput(t, chat, "")
	in.Agent.Folder = dir
	in.Agent.FolderFirst = true
	gen, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	first := chat.reqs[0].Messages[0]
	if len(first.Content) != 2 || !strings.HasPrefix(first.Content[0].Text, folderMapHeader+"# shop\n") ||
		first.Content[1].Text != "Question: "+in.Query {
		t.Fatalf("folder-first: first message = %+v", first.Content)
	}
	if chat.reqs[0].System != agentFolderFirstPrompt("sqlite") {
		t.Error("folder-first: system prompt is not the folder-first prompt")
	}
	if gen.SQL != q || gen.ContextTokens <= 0 {
		t.Errorf("gen = %+v", gen)
	}

	bad := agentInput(t, newScriptedChat(submit("t1", q)), "")
	bad.Agent.FolderFirst = true
	if _, err := (agentStrategy{}).Generate(bad, "claude-haiku-5-5", quietLog()); err == nil {
		t.Error("folder-first without a folder should fail")
	}
}

// The SQL guide is appended to the system prompt only when asked for.
func TestAgentSQLGuidePrompt(t *testing.T) {
	q := "SELECT COUNT(*) FROM orders"
	for _, on := range []bool{false, true} {
		chat := newScriptedChat(submit("t1", q))
		in := agentInput(t, chat, "")
		in.Agent.SQLGuide = on
		if _, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog()); err != nil {
			t.Fatal(err)
		}
		want := agentSystemPrompt("sqlite")
		if on {
			want += agentSQLGuide
		}
		if chat.reqs[0].System != want {
			t.Errorf("guide %v: system prompt does not match", on)
		}
	}
}

// The required end-to-end run: map, area, table page, then submit.
func TestAgentFolderEndToEnd(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	orders, _, area := fixturePages(t, dir)
	q := "SELECT COUNT(*) FROM orders WHERE status = 'Shipped'"
	chat := newScriptedChat(
		callTool("t1", toolRead, map[string]any{"path": "README.md"}),
		callTool("t2", toolRead, map[string]any{"path": area + "/_area.md"}),
		callTool("t3", toolRead, map[string]any{"path": orders}),
		submit("t4", q),
	)
	in := agentInput(t, chat, "")
	in.ContextBudget = 1 // only one table in the routed context
	in.Agent.Folder = dir
	var tools []AskToolEvent
	in.OnEvent = func(e AskEvent) {
		if te, ok := e.(AskToolEvent); ok {
			tools = append(tools, te)
		}
	}
	gen, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if gen.SQL != q || gen.Iterations != 4 {
		t.Fatalf("gen = %+v", gen)
	}
	if strings.Join(gen.RetrievedTables, ",") != "orders" {
		t.Errorf("retrieved = %v", gen.RetrievedTables)
	}

	// The conversation stays append-only and each result answers its call.
	for i := 1; i < len(chat.reqs); i++ {
		prev := chat.reqs[i-1].Messages
		if !reflect.DeepEqual(chat.reqs[i].Messages[:len(prev)], prev) {
			t.Fatalf("request %d does not extend request %d", i+1, i)
		}
	}
	res := lastMessage(chat.reqs[1]).Content[0]
	if res.ToolUseID != "t1" || res.IsError || !strings.Contains(res.Content, "README.md (") || !strings.Contains(res.Content, "## Areas") {
		t.Errorf("README result = %+v", res)
	}
	res = lastMessage(chat.reqs[2]).Content[0]
	if res.IsError || !strings.Contains(res.Content, "# Area") {
		t.Errorf("area result = %+v", res)
	}
	res = lastMessage(chat.reqs[3]).Content[0]
	if res.IsError || !strings.Contains(res.Content, "| status |") || !strings.Contains(res.Content, "## Foreign keys") {
		t.Errorf("table page result = %+v", res)
	}

	if len(tools) != 4 {
		t.Fatalf("tool events = %+v", tools)
	}
	for i, wantPrefix := range []string{"read README.md (", "read " + area + "/_area.md (", "read " + orders + " (", "accepted"} {
		if !strings.HasPrefix(tools[i].Summary, wantPrefix) || tools[i].IsError {
			t.Errorf("event %d summary = %q, want prefix %q", i, tools[i].Summary, wantPrefix)
		}
	}
	if !strings.HasSuffix(tools[2].Summary, " lines)") || tools[2].Name != toolRead || !strings.Contains(tools[2].Input, orders) {
		t.Errorf("table page event = %+v", tools[2])
	}
	if got := strings.Join(in.Trace.Iterations[2].ToolCalls, ","); got != toolRead {
		t.Errorf("trace tool calls = %q", got)
	}
}

// Folder tools alone never stop the run without an answer.
func TestAgentFolderAlwaysAnswers(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	q := "SELECT COUNT(*) FROM orders"
	chat := newScriptedChat(
		callTool("t1", toolLs, map[string]any{}),
		callTool("t2", toolGrep, map[string]any{"pattern": "status"}),
		callTool("t3", toolSearch, map[string]any{"query": "orders"}),
		submit("t4", q),
	)
	in := agentInput(t, chat, "")
	in.Agent.Folder = dir
	in.Agent.MaxTurns = 3
	gen, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if gen.SQL != q || len(chat.reqs) != 4 {
		t.Fatalf("gen = %+v after %d calls", gen, len(chat.reqs))
	}
	last := lastMessage(chat.reqs[3]).Content
	if last[len(last)-1].Text != agentFinalText || last[0].ToolUseID != "t3" {
		t.Errorf("final request = %+v", last)
	}
	// An unknown tool still gets an error result naming the folder tools.
	e := folderEnv(t, dir)
	if out := callFolder(e, "cat", map[string]any{}); !out.IsError || !strings.Contains(out.Content, "ls, read, grep, search") {
		t.Errorf("unknown tool = %+v", out)
	}
}

// Phase 3 result checks still run with the folder on.
func TestAgentFolderWithResultChecks(t *testing.T) {
	dir := compileFixtureFolder(t, db.PrivacySamples)
	chat := newScriptedChat(
		callTool("t1", toolRead, map[string]any{"path": "README.md"}),
		submit("t2", emptySQL),
		submit("t3", emptySQL),
	)
	in := agentInput(t, chat, "")
	in.Agent.Folder = dir
	gen, err := (agentStrategy{}).Generate(in, "claude-haiku-5-5", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	if gen.SQL != emptySQL || len(chat.reqs) != 3 {
		t.Fatalf("gen = %+v after %d calls", gen, len(chat.reqs))
	}
	fb := lastMessage(chat.reqs[2]).Content[0]
	if !strings.Contains(fb.Content, "The result has 0 rows.") {
		t.Errorf("check feedback = %+v", fb)
	}
	if strings.Join(gen.ResultChecks, ",") != checkEmpty+",unchanged" {
		t.Errorf("result checks = %v", gen.ResultChecks)
	}
}

// ---------- bird-eval ----------

func TestVariantFolder(t *testing.T) {
	base := defaultBirdOpts()
	on := base
	on.Folder = true
	if v := on.variant(AskModeAgent); v != "folder=on" {
		t.Errorf("variant = %q", v)
	}
	if on.caseKey(AskModeAgent, 7, "m") == base.caseKey(AskModeAgent, 7, "m") {
		t.Error("folder should change the agent key")
	}
	for _, m := range []AskPipelineMode{AskModeRouted, AskModeFullSchema, AskModeLegacyAgent} {
		if on.caseKey(m, 7, "m") != base.caseKey(m, 7, "m") {
			t.Errorf("folder should not change the %s key", m)
		}
	}
	if base.caseKey(AskModeAgent, 7, "m") != (birdCaseResult{Mode: "agent", QuestionID: 7, Evidence: true, Model: "m"}).key() {
		t.Error("default agent key changed")
	}
}

// bird-eval --folder compiles the folder next to the store on the fly, with
// no LLM pass, and leaves a current one alone.
func TestPrepareBirdFolderCompilesOnTheFly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	dbRoot := filepath.Join(root, "bird")
	sqlitePath := filepath.Join(dbRoot, "shop", "shop.sqlite")
	if err := os.MkdirAll(filepath.Dir(sqlitePath), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := sql.Open("sqlite3", sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"CREATE TABLE customers (id INTEGER PRIMARY KEY, city TEXT)",
		"CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER REFERENCES customers(id), status TEXT)",
		"INSERT INTO customers VALUES (1, 'Paris')",
		"INSERT INTO orders VALUES (1, 1, 'Shipped')",
	} {
		if _, err := w.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()

	work := filepath.Join(home, ".sqllm", "eval", "bird")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, cleanup, err := prepareBirdStore(bench.BIRD{DBRoot: dbRoot}, "shop", work, &countingEmbedder{}, "e", "", log)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	metaPath := benchStorePath(work, "shop", sqlitePath)

	dir, err := prepareBirdFolder(store, metaPath, "shop", db.PrivacySamples, log)
	if err != nil {
		t.Fatal(err)
	}
	if dir != strings.TrimSuffix(metaPath, ".meta.db")+".folder" || filepath.Dir(dir) != work {
		t.Errorf("folder path = %s (store %s)", dir, metaPath)
	}
	f, err := openAgentFolder(dir, db.PrivacySamples)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.Map, "# shop") || len(f.tablePage) != 2 {
		t.Errorf("map = %q, pages = %v", f.Map, f.tablePage)
	}
	f.Close()

	// Current: nothing is rewritten; a note survives.
	readme := filepath.Join(dir, "README.md")
	data, _ := os.ReadFile(readme)
	writeFile(t, readme, string(data)+"\nOrders ship from Paris.\n")
	before, _ := os.Stat(readme)
	if _, err := prepareBirdFolder(store, metaPath, "shop", db.PrivacySamples, log); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(readme)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("a current folder should not be rewritten")
	}
	// Stale: a missing page is written again.
	page := filepath.Join(dir, filepath.FromSlash(strings.TrimSpace(f.tablePage["orders"])))
	if err := os.Remove(page); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareBirdFolder(store, metaPath, "shop", db.PrivacySamples, log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(page); err != nil {
		t.Errorf("stale folder not repaired: %v", err)
	}
	if data, _ := os.ReadFile(readme); !strings.Contains(string(data), "Orders ship from Paris.") {
		t.Error("README notes lost")
	}
	// A stricter run re-renders the folder under its own mode.
	if _, err := prepareBirdFolder(store, metaPath, "shop", db.PrivacySchema, log); err != nil {
		t.Fatal(err)
	}
	if f, err := openAgentFolder(dir, db.PrivacySchema); err != nil {
		t.Errorf("after a schema-mode compile: %v", err)
	} else {
		f.Close()
	}
}
