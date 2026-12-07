package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/internal/server"
)

const serveTestModel = "claude-haiku-5-5"

// withUsage makes a scripted turn report token usage.
func withUsage(turn agentTurn, in, out int64) agentTurn {
	return func(req llm.ConverseRequest) (*llm.ConverseResponse, error) {
		resp, err := turn(req)
		if resp != nil {
			resp.Usage = llm.Usage{InputTokens: in, OutputTokens: out}
		}
		return resp, err
	}
}

func turnCost(in, out int64) float64 {
	return llm.EstimateUsageCost(serveTestModel, llm.Usage{InputTokens: in, OutputTokens: out}, false)
}

// fakeAsker is the serve adapter on a temp SQLite database, with chat
// clients from newChat (one per question).
func fakeAsker(t *testing.T, newChat func() llm.Client) *pipelineAsker {
	t.Helper()
	return &pipelineAsker{
		rt:     &runtimecfg.Runtime{DatabaseURL: newAgentTarget(t), Models: runtimecfg.Models{SQL: serveTestModel}, Privacy: "samples"},
		store:  &memStore{tables: agentStoreTables()},
		budget: AgentBudget{}.withDefaults(),
		log:    quietLog(),
		clients: func(*runtimecfg.Runtime) (askClients, error) {
			c := newChat()
			return askClients{ask: c, plain: c, repair: c}, nil
		},
	}
}

type wireEventT struct {
	Type string
	Data map[string]any
}

func streamAsk(t *testing.T, ts *httptest.Server, q string) (int, []wireEventT) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"question": q})
	resp, err := http.Post(ts.URL+"/api/ask", "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out []wireEventT
	var cur wireEventT
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.Data); err != nil {
				t.Fatalf("bad data line %q: %v", line, err)
			}
		case line == "":
			out = append(out, cur)
			cur = wireEventT{}
		}
	}
	return resp.StatusCode, out
}

func eventTypes(evs []wireEventT) string {
	s := make([]string, len(evs))
	for i, e := range evs {
		s[i] = e.Type
	}
	return strings.Join(s, ",")
}

func TestServeStreamsAFakeAgentRun(t *testing.T) {
	asker := fakeAsker(t, func() llm.Client {
		return newScriptedChat(
			withUsage(runQ("q1", "SELECT status, COUNT(*) FROM orders GROUP BY status"), 1000, 100),
			withUsage(submit("s1", "SELECT COUNT(*) AS shipped FROM orders WHERE status = 'Shipped'"), 1200, 50),
		)
	})
	ledgerPath := filepath.Join(t.TempDir(), "ledger.jsonl")
	ledger, err := server.OpenLedger(ledgerPath, 0.30, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{
		Asker: asker, Ledger: ledger, ReserveUSD: DefaultAgentMaxCostUSD,
		Info: staticInfo{server.Info{Database: "shop", Tables: 2, Model: serveTestModel, Privacy: "samples"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, evs := streamAsk(t, ts, "How many orders are shipped?")
	if status != 200 || eventTypes(evs) != "context,tool,tool,sql,result,present,done" {
		t.Fatalf("status %d, events %s", status, eventTypes(evs))
	}
	ctx := evs[0].Data
	if ctx["mode"] != "whole" || len(ctx["tables"].([]any)) != 2 || ctx["tokens"].(float64) <= 0 {
		t.Errorf("context = %v", ctx)
	}
	tool := evs[1].Data
	if tool["turn"].(float64) != 1 || tool["name"] != "run_query" || tool["summary"] != "3 rows" || tool["error"] != false ||
		!strings.HasPrefix(tool["input"].(string), "SELECT status") {
		t.Errorf("tool = %v", tool)
	}
	if evs[2].Data["name"] != "submit_sql" || evs[2].Data["summary"] != "accepted" || evs[2].Data["turn"].(float64) != 2 {
		t.Errorf("submit = %v", evs[2].Data)
	}
	if evs[3].Data["sql"] != "SELECT COUNT(*) AS shipped FROM orders WHERE status = 'Shipped'" || evs[3].Data["repaired"] != false {
		t.Errorf("sql = %v", evs[3].Data)
	}
	res := evs[4].Data
	if !reflect.DeepEqual(res["columns"], []any{"shipped"}) || !reflect.DeepEqual(res["rows"], []any{[]any{"12"}}) || res["truncated"] != false {
		t.Errorf("result = %v", res)
	}
	if evs[5].Data["kind"] != "number" {
		t.Errorf("present = %v", evs[5].Data)
	}
	done := evs[6].Data
	wantCost := turnCost(1000, 100) + turnCost(1200, 50)
	if done["turns"].(float64) != 2 || done["tool_calls"].(float64) != 2 || math.Abs(done["cost_usd"].(float64)-wantCost) > 1e-12 ||
		done["input_tokens"].(float64) != 2200 || done["output_tokens"].(float64) != 150 {
		t.Errorf("done = %v, want cost %v", done, wantCost)
	}
	if spent, _ := ledger.Status(); math.Abs(spent-wantCost) > 1e-12 {
		t.Errorf("ledger spent = %v, want %v", spent, wantCost)
	}
	data, _ := os.ReadFile(ledgerPath)
	if strings.Count(string(data), "\n") != 1 {
		t.Errorf("ledger = %q", data)
	}
}

// SQL that no repair can fix (EXPLAIN fails on every attempt) is a query
// error, and the run still ends with done.
func TestServeQueryErrorIsKindQuery(t *testing.T) {
	asker := fakeAsker(t, func() llm.Client {
		c := newScriptedChat(sayText("```sql\nSELECT nope FROM orders\n```"))
		c.fakeLLM.reply = "SELECT nope FROM orders" // every repair attempt
		return c
	})
	var evs []server.Event
	err := asker.Ask(context.Background(), "q", func(e server.Event) { evs = append(evs, e) })
	var ae *server.AskError
	if !errors.As(err, &ae) || ae.Kind != server.KindQuery {
		t.Fatalf("err = %v", err)
	}
	if len(evs) == 0 || evs[len(evs)-1].Type != server.EventDone {
		t.Fatalf("events = %v", evs)
	}
}

// Two questions at once: each done event carries its own cost.
func TestServePerQuestionCostDoesNotMix(t *testing.T) {
	var barrier sync.WaitGroup
	barrier.Add(2)
	meet := func(turn agentTurn) agentTurn {
		return func(req llm.ConverseRequest) (*llm.ConverseResponse, error) {
			barrier.Done()
			barrier.Wait() // both questions are mid-run here
			return turn(req)
		}
	}
	asker := fakeAsker(t, func() llm.Client {
		// The usage depends on the question, read from the first message.
		return newScriptedChat(func(req llm.ConverseRequest) (*llm.ConverseResponse, error) {
			in := int64(1000)
			if strings.Contains(req.Messages[0].Content[0].Text, "Question: big") {
				in = 50000
			}
			return withUsage(meet(submit("s", "SELECT 1")), in, 10)(req)
		})
	})
	costs := map[string]float64{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, q := range []string{"small", "big"} {
		wg.Add(1)
		go func(q string) {
			defer wg.Done()
			err := asker.Ask(context.Background(), q, func(e server.Event) {
				if d, ok := e.Data.(server.DoneData); ok {
					mu.Lock()
					costs[q] = d.CostUSD
					mu.Unlock()
				}
			})
			if err != nil {
				t.Error(err)
			}
		}(q)
	}
	wg.Wait()
	if math.Abs(costs["small"]-turnCost(1000, 10)) > 1e-12 || math.Abs(costs["big"]-turnCost(50000, 10)) > 1e-12 {
		t.Fatalf("costs = %v", costs)
	}
}

func TestServeAskStopsWhenCanceled(t *testing.T) {
	chat := newScriptedChat(submit("s", "SELECT 1"))
	asker := fakeAsker(t, func() llm.Client { return chat })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := asker.Ask(ctx, "q", func(server.Event) {})
	if !errors.Is(err, context.Canceled) || len(chat.reqs) != 0 {
		t.Fatalf("err = %v, model calls = %d", err, len(chat.reqs))
	}
}

// A nil OnEvent and a set one give the same result and the same model
// requests: the hook only observes.
func TestNilOnEventChangesNothing(t *testing.T) {
	path := newAgentTarget(t)
	run := func(hook func(AskEvent)) (*AskPipelineResult, *scriptedChat) {
		chat := newScriptedChat(
			runQ("q1", "SELECT status FROM orders LIMIT 2"),
			callTool("d1", toolDescribeTable, map[string]any{"table": "customers"}),
			submit("s1", "SELECT COUNT(*) FROM orders"),
		)
		res, err := RunAskPipeline(AskPipelineInput{
			Query:           "How many orders?",
			Runtime:         &runtimecfg.Runtime{DatabaseURL: path},
			Store:           &memStore{tables: agentStoreTables()},
			AskClient:       chat,
			EnableExecution: true,
			Mode:            AskModeAgent,
			Log:             quietLog(),
			OnEvent:         hook,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res, chat
	}
	plain, plainChat := run(nil)
	var kinds []string
	hooked, hookedChat := run(func(e AskEvent) { kinds = append(kinds, reflect.TypeOf(e).Name()) })

	if !reflect.DeepEqual(plain, hooked) {
		t.Errorf("results differ:\n%+v\n%+v", plain, hooked)
	}
	if !reflect.DeepEqual(plainChat.reqs, hookedChat.reqs) {
		t.Error("model requests differ")
	}
	want := "AskContextEvent,AskToolEvent,AskToolEvent,AskToolEvent,AskSQLEvent,AskResultEvent,AskDoneEvent"
	if got := strings.Join(kinds, ","); got != want {
		t.Errorf("events = %s", got)
	}
}

func TestDatabaseNameHidesPaths(t *testing.T) {
	cases := map[string]string{
		`G:\data\bird\california_schools.sqlite`:             "california_schools",
		"file:/srv/db/shop.db?mode=ro":                       "shop",
		"./local.db":                                         "local",
		"postgres://user:secret@db.example.com:5432/sales?x": "sales",
	}
	for in, want := range cases {
		if got := databaseName(in); got != want {
			t.Errorf("databaseName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadServeExamples(t *testing.T) {
	if got, err := loadServeExamples(""); err != nil || got != nil {
		t.Fatalf("empty path: %v %v", got, err)
	}
	p := filepath.Join(t.TempDir(), "ex.json")
	_ = os.WriteFile(p, []byte(`["How many schools?", "  ", "Top 5 counties"]`), 0o600)
	got, err := loadServeExamples(p)
	if err != nil || !reflect.DeepEqual(got, []string{"How many schools?", "Top 5 counties"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	_ = os.WriteFile(p, []byte(`{"q": 1}`), 0o600)
	if _, err := loadServeExamples(p); err == nil {
		t.Fatal("an object should be refused")
	}
}

func TestServeReplayFlags(t *testing.T) {
	ctx := context.Background()
	if err := runServe(ctx, serveOptions{Replay: "a.json", Record: "b.json"}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("replay with record: %v", err)
	}
	// A missing replay file fails before any profile is read or port opened.
	missing := filepath.Join(t.TempDir(), "missing.json")
	if err := runServe(ctx, serveOptions{Replay: missing, Addr: "127.0.0.1:0"}); err == nil || !strings.Contains(err.Error(), "replay file") {
		t.Fatalf("missing replay file: %v", err)
	}
}

func TestClassifyAskError(t *testing.T) {
	cases := map[string]server.ErrorKind{
		"query validation failed after 3 repair attempts: no such column": server.KindQuery,
		"unsafe query detected: only SELECT":                              server.KindQuery,
		"agent produced no SQL: turn budget used":                         server.KindProvider,
		"agent turn 1 failed: HTTP 401: bad key sk-xyz":                   server.KindProvider,
	}
	for msg, kind := range cases {
		var ae *server.AskError
		if err := classifyAskError(errors.New(msg)); !errors.As(err, &ae) || ae.Kind != kind || strings.Contains(ae.Message, "sk-") {
			t.Errorf("%q -> %v", msg, err)
		}
	}
}
