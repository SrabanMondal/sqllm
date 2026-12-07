package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleReplay = "testdata/replay-sample.json"

// noSleep records the waits a Replay asks for instead of sleeping.
type noSleep struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (n *noSleep) sleep(_ context.Context, d time.Duration) error {
	n.mu.Lock()
	n.waits = append(n.waits, d)
	n.mu.Unlock()
	return nil
}

func loadSample(t *testing.T) *Replay {
	t.Helper()
	r, err := LoadReplay(sampleReplay)
	if err != nil {
		t.Fatal(err)
	}
	r.Sleep = (&noSleep{}).sleep
	return r
}

// replayServer serves a Replay the way `sqllm serve --replay` does: no ledger.
func replayServer(t *testing.T, r *Replay) *httptest.Server {
	t.Helper()
	s, err := New(Config{Asker: r, Info: r, Examples: r.Questions(), PerIPPerHour: -1})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestSampleReplayFile(t *testing.T) {
	r := loadSample(t)
	qs := r.Questions()
	if len(qs) != 3 {
		t.Fatalf("questions = %q", qs)
	}
	kinds := map[string]bool{}
	toolError := false
	for _, q := range qs {
		var result ResultData
		for _, e := range r.answers[questionKey(q)].Events {
			d, _ := decodeEventData(e)
			switch v := d.(type) {
			case ResultData:
				result = v
			case ToolData:
				toolError = toolError || v.Error
			}
		}
		kinds[ChoosePresentation(result.Columns, result.Rows).Kind] = true
	}
	for _, k := range []string{PresentNumber, PresentBar, PresentLine} {
		if !kinds[k] {
			t.Errorf("sample has no %s answer (has %v)", k, kinds)
		}
	}
	if !toolError {
		t.Error("sample has no tool error")
	}
	if in := r.Info(); in.Tables < 1000 || !in.Replay {
		t.Errorf("info = %+v", in)
	}
}

func TestReplayMatchesQuestionLoosely(t *testing.T) {
	ts := replayServer(t, loadSample(t))
	resp, evs := ask(t, ts, "  how many CHARTER schools   are in los angeles county?\n")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	want := "context,tool,tool,tool,tool,tool,tool,sql,result,present,done"
	if got := types(evs); got != want {
		t.Fatalf("events = %s", got)
	}
	var p PresentData
	_ = json.Unmarshal([]byte(evs[9].Data), &p)
	if p.Kind != PresentNumber || p.ValueColumn != "charter_schools" {
		t.Errorf("present = %s", evs[9].Data)
	}
	var tool ToolData
	_ = json.Unmarshal([]byte(evs[3].Data), &tool)
	if !tool.Error {
		t.Errorf("third tool should be the recorded error: %s", evs[3].Data)
	}
	var done DoneData
	_ = json.Unmarshal([]byte(evs[10].Data), &done)
	if done.CostUSD != 0.0019 || done.Turns != 6 {
		t.Errorf("done = %s", evs[10].Data)
	}
}

func TestReplayBarAnswer(t *testing.T) {
	ts := replayServer(t, loadSample(t))
	_, evs := ask(t, ts, "Which 8 counties have the most schools with an average SAT math score above 600?")
	var p PresentData
	for _, e := range evs {
		if e.Type == EventPresent {
			_ = json.Unmarshal([]byte(e.Data), &p)
		}
	}
	if p.Kind != PresentBar || p.LabelColumn != "County" {
		t.Fatalf("present = %+v (events %s)", p, types(evs))
	}
}

func TestReplayUnknownQuestion(t *testing.T) {
	ts := replayServer(t, loadSample(t))
	_, evs := ask(t, ts, "What is the meaning of life?")
	if got := types(evs); got != "error" {
		t.Fatalf("events = %s", got)
	}
	e := errorOf(t, evs)
	if e.Kind != KindBadRequest || !strings.Contains(e.Message, "offline demo") {
		t.Fatalf("error = %+v", e)
	}
}

func TestReplayCapsDelays(t *testing.T) {
	data := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	r, err := NewReplay(ReplayFile{Answers: []ReplayAnswer{{
		Question: "q",
		Events: []ReplayEvent{
			{Type: EventContext, Data: data(ContextData{Mode: "routed", Tables: []string{"a"}}), DelayMs: 60000},
			{Type: EventTool, Data: data(ToolData{Name: "run_query"}), DelayMs: 250},
			{Type: EventSQL, Data: data(SQLData{SQL: "SELECT 1"}), DelayMs: 0},
			{Type: EventDone, Data: data(DoneData{Turns: 1}), DelayMs: 3001},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ns := &noSleep{}
	r.Sleep = ns.sleep
	var got []string
	if err := r.Ask(context.Background(), "Q", func(e Event) { got = append(got, e.Type) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "context,tool,sql,done" {
		t.Fatalf("events = %v", got)
	}
	want := []time.Duration{3 * time.Second, 250 * time.Millisecond, 3 * time.Second}
	if len(ns.waits) != len(want) {
		t.Fatalf("waits = %v", ns.waits)
	}
	for i := range want {
		if ns.waits[i] != want[i] {
			t.Errorf("wait %d = %v, want %v", i, ns.waits[i], want[i])
		}
	}
}

func TestReplayStopsWhenCanceled(t *testing.T) {
	r := loadSample(t)
	r.Sleep = sleepCtx
	r.MaxDelay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := r.Ask(ctx, r.Questions()[0], func(Event) { t.Error("emitted after cancel") })
	if err == nil {
		t.Fatal("no error after cancel")
	}
}

func TestReplayErrorEventEndsTheRun(t *testing.T) {
	data := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	r, err := NewReplay(ReplayFile{Answers: []ReplayAnswer{{
		Question: "q",
		Events: []ReplayEvent{
			{Type: EventSQL, Data: data(SQLData{SQL: "SELECT x"})},
			{Type: EventError, Data: data(ErrorData{Kind: KindQuery, Message: "The query failed: no such column: x"})},
			{Type: EventDone, Data: data(DoneData{Turns: 2})},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	r.Sleep = (&noSleep{}).sleep
	ts := replayServer(t, r)
	_, evs := ask(t, ts, "q")
	if got := types(evs); got != "sql,error,done" {
		t.Fatalf("events = %s", got)
	}
	if e := errorOf(t, evs); e.Kind != KindQuery || !strings.Contains(e.Message, "no such column") {
		t.Errorf("error = %+v", e)
	}
}

func TestReplayRejectsBadFiles(t *testing.T) {
	for name, f := range map[string]ReplayFile{
		"unknown type": {Answers: []ReplayAnswer{{Question: "q", Events: []ReplayEvent{{Type: "thinking"}}}}},
		"bad data":     {Answers: []ReplayAnswer{{Question: "q", Events: []ReplayEvent{{Type: EventTool, Data: json.RawMessage(`{"turn":"x"}`)}}}}},
		"no question":  {Answers: []ReplayAnswer{{Question: "  "}}},
	} {
		if _, err := NewReplay(f); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestReplayInfo(t *testing.T) {
	r := loadSample(t)
	ts := replayServer(t, r)
	resp, err := http.Get(ts.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got InfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Replay || got.Tables != 1013 || got.Database != "california_schools" || got.Budget != (BudgetInfo{}) {
		t.Errorf("info = %+v", got)
	}
	if strings.Join(got.Examples, "|") != strings.Join(r.Questions(), "|") || len(got.Examples) != 3 {
		t.Errorf("examples = %q", got.Examples)
	}
}
