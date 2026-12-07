package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- fakes and helpers ----------

type askFunc func(ctx context.Context, q string, emit func(Event)) error

func (f askFunc) Ask(ctx context.Context, q string, emit func(Event)) error { return f(ctx, q, emit) }

type fixedInfo Info

func (i fixedInfo) Info() Info { return Info(i) }

// scriptedRun emits a whole fake agent run with the given cost.
func scriptedRun(cost float64) askFunc {
	return func(_ context.Context, _ string, emit func(Event)) error {
		emit(Event{Type: EventContext, Data: ContextData{Mode: "whole", Tables: []string{"orders"}, Tokens: 120}})
		emit(Event{Type: EventTool, Data: ToolData{Turn: 1, Name: "run_query", Input: "SELECT 1", Summary: "1 row", Ms: 3}})
		emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT COUNT(*) FROM orders"}})
		emit(Event{Type: EventResult, Data: ResultData{Columns: []string{"n"}, Rows: [][]string{{"25"}}}})
		emit(Event{Type: EventDone, Data: DoneData{Turns: 2, ToolCalls: 1, CostUSD: cost, InputTokens: 900, OutputTokens: 40, LatencyMs: 10}})
		return nil
	}
}

func newLedger(t *testing.T, capUSD float64) *Ledger {
	t.Helper()
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.jsonl"), capUSD, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func newTestServer(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	if cfg.Info == nil {
		cfg.Info = fixedInfo{Database: "shop", Tables: 2, Model: "m", Privacy: "samples"}
	}
	if cfg.Ledger == nil {
		cfg.Ledger = newLedger(t, 1)
	}
	if cfg.ReserveUSD == 0 {
		cfg.ReserveUSD = 0.02
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

type sseEvent struct {
	Type string
	Data string
}

func readSSE(t *testing.T, r io.Reader) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.Data = strings.TrimPrefix(line, "data: ")
		case line == "":
			if cur.Type != "" {
				out = append(out, cur)
			}
			cur = sseEvent{}
		}
	}
	return out
}

func post(t *testing.T, ts *httptest.Server, body string, hdr map[string]string) (*http.Response, []sseEvent) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/ask", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp, readSSE(t, resp.Body)
}

func ask(t *testing.T, ts *httptest.Server, q string) (*http.Response, []sseEvent) {
	b, _ := json.Marshal(askRequest{Question: q})
	return post(t, ts, string(b), nil)
}

func types(evs []sseEvent) string {
	var s []string
	for _, e := range evs {
		s = append(s, e.Type)
	}
	return strings.Join(s, ",")
}

func errorOf(t *testing.T, evs []sseEvent) ErrorData {
	t.Helper()
	for _, e := range evs {
		if e.Type == EventError {
			var d ErrorData
			if err := json.Unmarshal([]byte(e.Data), &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("no error event in %s", types(evs))
	return ErrorData{}
}

// ---------- the stream ----------

func TestAskStreamsEvents(t *testing.T) {
	ledger := newLedger(t, 1)
	ts := newTestServer(t, Config{Asker: scriptedRun(0.0042), Ledger: ledger})
	resp, evs := ask(t, ts, "How many orders?")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if got := types(evs); got != "context,tool,sql,result,present,done" {
		t.Fatalf("events = %s", got)
	}
	var p PresentData
	if err := json.Unmarshal([]byte(evs[4].Data), &p); err != nil || p.Kind != PresentNumber || p.ValueColumn != "n" {
		t.Errorf("present = %s (%v)", evs[4].Data, err)
	}
	var tool map[string]any
	_ = json.Unmarshal([]byte(evs[1].Data), &tool)
	for _, k := range []string{"turn", "name", "input", "summary", "error", "ms"} {
		if _, ok := tool[k]; !ok {
			t.Errorf("tool event lacks %q: %s", k, evs[1].Data)
		}
	}
	if spent, _ := ledger.Status(); spent != 0.0042 {
		t.Errorf("ledger spent = %v, want the done cost", spent)
	}
}

func TestAskErrorComesBeforeDoneAndLeaksNothing(t *testing.T) {
	leaky := askFunc(func(_ context.Context, _ string, emit func(Event)) error {
		emit(Event{Type: EventDone, Data: DoneData{CostUSD: 0.001}})
		return fmt.Errorf(`call failed: key sk-ant-abcdefghijklmnop at C:\Users\me\.env: panic trace`)
	})
	ts := newTestServer(t, Config{Asker: leaky})
	_, evs := ask(t, ts, "q")
	if got := types(evs); got != "error,done" {
		t.Fatalf("events = %s", got)
	}
	e := errorOf(t, evs)
	if e.Kind != KindProvider || strings.Contains(evs[0].Data, "sk-") || strings.Contains(evs[0].Data, `Users`) || strings.Contains(evs[0].Data, "panic") {
		t.Fatalf("error = %s", evs[0].Data)
	}

	query := askFunc(func(_ context.Context, _ string, emit func(Event)) error {
		emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT x"}})
		emit(Event{Type: EventDone, Data: DoneData{}})
		return NewError(KindQuery, `The query failed: no such column: x (file /home/u/db/shop.db)`, errors.New("raw"))
	})
	ts = newTestServer(t, Config{Asker: query})
	_, evs = ask(t, ts, "q")
	if got := types(evs); got != "sql,error,done" {
		t.Fatalf("events = %s", got)
	}
	if e := errorOf(t, evs); e.Kind != KindQuery || !strings.Contains(e.Message, "no such column: x") || strings.Contains(e.Message, "/home") {
		t.Fatalf("query error = %+v", e)
	}
}

func TestAskWithoutDoneChargesTheReserve(t *testing.T) {
	ledger := newLedger(t, 1)
	fail := askFunc(func(context.Context, string, func(Event)) error { return errors.New("boom") })
	ts := newTestServer(t, Config{Asker: fail, Ledger: ledger, ReserveUSD: 0.02})
	_, evs := ask(t, ts, "q")
	if types(evs) != "error" {
		t.Fatalf("events = %s", types(evs))
	}
	if spent, _ := ledger.Status(); spent != 0.02 {
		t.Errorf("spent = %v, want the reserve", spent)
	}
}

func TestAskPanicIsAnError(t *testing.T) {
	ts := newTestServer(t, Config{Asker: askFunc(func(context.Context, string, func(Event)) error { panic("secret detail") })})
	_, evs := ask(t, ts, "q")
	if e := errorOf(t, evs); e.Kind != KindProvider || strings.Contains(e.Message, "secret") {
		t.Fatalf("error = %+v", e)
	}
}

// ---------- guards ----------

func TestBudgetRefusal(t *testing.T) {
	ledger := newLedger(t, 0.05)
	r, _ := ledger.Reserve(0.02)
	_ = r.Commit(0.04) // spent 0.04 of 0.05
	var calls atomic.Int32
	asker := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		calls.Add(1)
		return scriptedRun(0.001)(ctx, q, emit)
	})
	ts := newTestServer(t, Config{Asker: asker, Ledger: ledger, ReserveUSD: 0.02})
	resp, evs := ask(t, ts, "q")
	if resp.StatusCode != http.StatusTooManyRequests || types(evs) != "error" || errorOf(t, evs).Kind != KindBudget {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
	if calls.Load() != 0 {
		t.Error("the asker ran despite the budget")
	}
	if spent, _ := ledger.Status(); spent != 0.04 {
		t.Errorf("spent = %v", spent)
	}

	// The same question fits a higher cap.
	ts = newTestServer(t, Config{Asker: asker, Ledger: newLedger(t, 0.30), ReserveUSD: 0.02})
	if resp, _ := ask(t, ts, "q"); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestRateLimitPerIP(t *testing.T) {
	ts := newTestServer(t, Config{Asker: scriptedRun(0), PerIPPerHour: 2})
	for i := 0; i < 2; i++ {
		if resp, _ := ask(t, ts, "q"); resp.StatusCode != 200 {
			t.Fatalf("question %d: status %d", i+1, resp.StatusCode)
		}
	}
	resp, evs := ask(t, ts, "q")
	if resp.StatusCode != http.StatusTooManyRequests || errorOf(t, evs).Kind != KindLimit {
		t.Fatalf("third: status %d, %s", resp.StatusCode, types(evs))
	}
	// X-Forwarded-For is ignored without --trust-proxy.
	if resp, _ := post(t, ts, `{"question":"q"}`, map[string]string{"X-Forwarded-For": "9.9.9.9"}); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("spoofed header got status %d", resp.StatusCode)
	}

	// With trust-proxy the last X-Forwarded-For entry is the client.
	ts = newTestServer(t, Config{Asker: scriptedRun(0), PerIPPerHour: 1, TrustProxy: true})
	h := func(xff string) map[string]string { return map[string]string{"X-Forwarded-For": xff} }
	if resp, _ := post(t, ts, `{"question":"q"}`, h("1.1.1.1, 2.2.2.2")); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp, _ := post(t, ts, `{"question":"q"}`, h("7.7.7.7, 2.2.2.2")); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("same proxy-seen client: status %d", resp.StatusCode)
	}
	if resp, _ := post(t, ts, `{"question":"q"}`, h("3.3.3.3")); resp.StatusCode != 200 {
		t.Fatalf("other client: status %d", resp.StatusCode)
	}
}

func TestRateLimiterWindow(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	l := NewRateLimiter(1, time.Hour, func() time.Time { return now })
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("first")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("second in the hour")
	}
	now = now.Add(61 * time.Minute)
	ok, undo := l.Allow("a")
	if !ok {
		t.Fatal("after the hour")
	}
	undo()
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("undo did not free the slot")
	}
}

func TestConcurrencyLimit(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	blocking := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		entered <- struct{}{}
		<-release
		return scriptedRun(0)(ctx, q, emit)
	})
	ledger := newLedger(t, 1)
	ts := newTestServer(t, Config{Asker: blocking, MaxConcurrent: 1, PerIPPerHour: 2, Ledger: ledger})

	var wg sync.WaitGroup
	wg.Add(1)
	var first *http.Response
	go func() {
		defer wg.Done()
		first, _ = ask(t, ts, "slow")
	}()
	<-entered

	start := time.Now()
	resp, evs := ask(t, ts, "q")
	if resp.StatusCode != http.StatusServiceUnavailable || errorOf(t, evs).Kind != KindLimit {
		t.Fatalf("status %d, %s", resp.StatusCode, types(evs))
	}
	if time.Since(start) > 2*time.Second {
		t.Error("the refusal waited instead of answering at once")
	}
	close(release)
	wg.Wait()
	if first.StatusCode != 200 {
		t.Fatalf("first: status %d", first.StatusCode)
	}
	// The refused question did not use the IP's hourly quota (2): one more fits.
	if resp, _ := ask(t, ts, "q"); resp.StatusCode != 200 {
		t.Fatalf("after release: status %d", resp.StatusCode)
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if ledger.reserved != 0 {
		t.Errorf("reservations left: %v", ledger.reserved)
	}
}

func TestBadRequests(t *testing.T) {
	var calls atomic.Int32
	asker := askFunc(func(context.Context, string, func(Event)) error { calls.Add(1); return nil })
	ts := newTestServer(t, Config{Asker: asker, MaxQuestionChars: 10, MaxBodyBytes: 200})
	cases := map[string]struct {
		body   string
		status int
	}{
		"bad json":   {`{"question":`, 400},
		"empty":      {`{"question":"   "}`, 400},
		"too long":   {`{"question":"12345678901"}`, 400},
		"too big":    {`{"question":"` + strings.Repeat("a", 300) + `"}`, 413},
		"wrong type": {`{"question":5}`, 400},
	}
	for name, c := range cases {
		resp, evs := post(t, ts, c.body, nil)
		if resp.StatusCode != c.status || errorOf(t, evs).Kind != KindBadRequest {
			t.Errorf("%s: status %d, %s", name, resp.StatusCode, types(evs))
		}
	}
	// Ten characters, counted as characters not bytes.
	if resp, _ := ask(t, ts, "éééééééééé"); resp.StatusCode != 200 {
		t.Errorf("10 runes: status %d", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Errorf("asker calls = %d", calls.Load())
	}
	if resp, err := http.Get(ts.URL + "/api/ask"); err != nil || resp.StatusCode < 400 {
		t.Errorf("GET /api/ask: %v %v", resp.StatusCode, err)
	}
}

func TestClientDisconnectCancelsTheRun(t *testing.T) {
	canceled := make(chan struct{})
	started := make(chan struct{})
	asker := askFunc(func(ctx context.Context, _ string, _ func(Event)) error {
		close(started)
		select {
		case <-ctx.Done():
			close(canceled)
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	})
	ts := newTestServer(t, Config{Asker: asker})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/ask", strings.NewReader(`{"question":"q"}`))
	go func() {
		<-started
		cancel()
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the run was not canceled")
	}
}

// A server ReadTimeout must not cancel an answer that streams for longer.
func TestReadTimeoutDoesNotCancelLongAnswers(t *testing.T) {
	asker := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(600 * time.Millisecond):
		}
		return scriptedRun(0)(ctx, q, emit)
	})
	s, err := New(Config{Asker: asker, Info: fixedInfo{}, Ledger: newLedger(t, 1), ReserveUSD: 0.02})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Config.ReadTimeout = 150 * time.Millisecond
	ts.Start()
	defer ts.Close()
	_, evs := ask(t, ts, "q")
	if types(evs) != "context,tool,sql,result,present,done" {
		t.Fatalf("events = %s", types(evs))
	}
}

// ---------- info and page ----------

func TestInfo(t *testing.T) {
	ledger := newLedger(t, 0.30)
	r, _ := ledger.Reserve(0.02)
	_ = r.Commit(0.01)
	ts := newTestServer(t, Config{Asker: scriptedRun(0), Ledger: ledger, Examples: []string{"How many orders?"}})
	resp, err := http.Get(ts.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	want := `{"budget":{"daily_cap_usd":0.3,"spent_today_usd":0.01},"database":"shop","examples":["How many orders?"],"model":"m","privacy":"samples","tables":2}`
	if string(b) != want {
		t.Fatalf("info = %s", b)
	}
}

func TestIndexIsEmbedded(t *testing.T) {
	ts := newTestServer(t, Config{Asker: scriptedRun(0)})
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<!DOCTYPE html>") || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestSafeMessage(t *testing.T) {
	in := `open C:\Users\me\data\shop.db: no such file; also /var/lib/x/y.db and token=sk-ant-api03-abcdefghijklmnopqrstu`
	out := SafeMessage(in)
	for _, bad := range []string{`C:\`, "/var/lib", "sk-ant"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q kept %q", out, bad)
		}
	}
	if got := SafeMessage("no such column: x"); got != "no such column: x" {
		t.Errorf("plain message changed: %q", got)
	}
}
