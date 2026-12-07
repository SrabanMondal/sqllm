package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/internal/server"
)

func fastLLMRetries(t *testing.T, d time.Duration) {
	t.Helper()
	t.Cleanup(llm.SetRetryDelayForTesting(func(int) time.Duration { return d }))
}

func provider503(llm.ConverseRequest) (*llm.ConverseResponse, error) {
	return nil, fmt.Errorf("LLM API request failed: HTTP 503: high demand")
}

func repeatTurn(turn agentTurn, n int) []agentTurn {
	out := make([]agentTurn, n)
	for i := range out {
		out[i] = turn
	}
	return out
}

func hasFinalRequest(reqs []llm.ConverseRequest) bool {
	for _, r := range reqs {
		for _, b := range lastMessage(r).Content {
			if b.Type == llm.BlockText && b.Text == agentFinalText {
				return true
			}
		}
	}
	return false
}

// Retries used up on a busy provider stop the agent: no forced final call.
func TestAgentStopsWhenProviderIsBusy(t *testing.T) {
	fastLLMRetries(t, time.Millisecond)
	chat := newScriptedChat(append([]agentTurn{runQ("a", "SELECT 1")}, repeatTurn(provider503, 20)...)...)
	_, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if !llm.IsBusy(err) {
		t.Fatalf("err = %v", err)
	}
	if len(chat.reqs) != 1+5 || hasFinalRequest(chat.reqs) {
		t.Fatalf("model calls = %d (want 1 + 5 tries), final call made = %t", len(chat.reqs), hasFinalRequest(chat.reqs))
	}
}

// The time budget running out while a busy provider is being retried is a
// busy stop too, not a reason for a final call.
func TestAgentWallBudgetDuringRetriesIsBusy(t *testing.T) {
	fastLLMRetries(t, 40*time.Millisecond)
	chat := newScriptedChat(repeatTurn(provider503, 50)...)
	in := agentInput(t, chat, "")
	in.Agent = AgentBudget{MaxWall: 100 * time.Millisecond}
	_, err := agentStrategy{}.Generate(in, "m", quietLog())
	if !llm.IsBusy(err) || hasFinalRequest(chat.reqs) {
		t.Fatalf("err = %v, final call made = %t", err, hasFinalRequest(chat.reqs))
	}
}

// providerAsker is the serve adapter with real OpenAI-compatible clients
// pointed at handler.
func providerAsker(t *testing.T, handler http.HandlerFunc, timeout time.Duration) (*pipelineAsker, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	a := fakeAsker(t, nil)
	a.timeout = timeout
	a.clients = func(rt *runtimecfg.Runtime) (askClients, error) {
		c, err := llm.NewClient(llm.Config{Provider: llm.ProviderOpenAI, BaseURL: ts.URL, Model: serveTestModel,
			HTTPClient: ts.Client(), Meter: rt.Meter, Pacer: &llm.Pacer{}, Log: quietLog()})
		return askClients{ask: c, plain: c, repair: c}, err
	}
	return a, ts
}

type eventLog struct {
	mu  sync.Mutex
	evs []server.Event
}

func (l *eventLog) emit(e server.Event) {
	l.mu.Lock()
	l.evs = append(l.evs, e)
	l.mu.Unlock()
}

func (l *eventLog) ofType(typ string) []server.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []server.Event
	for _, e := range l.evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func askKind(t *testing.T, err error) server.ErrorKind {
	t.Helper()
	var ae *server.AskError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, not an AskError", err)
	}
	return ae.Kind
}

// A provider that answers 503 to everything: one series of tries, a busy
// error, throttled retrying status events, no final call and no repair.
func TestServeBusyProvider(t *testing.T) {
	fastLLMRetries(t, time.Millisecond)
	var calls atomic.Int32
	a, _ := providerAsker(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":{"code":503,"message":"This model is currently experiencing high demand."}}`, http.StatusServiceUnavailable)
	}, time.Minute)
	var log eventLog
	err := a.Ask(context.Background(), "How many orders?", log.emit)
	if askKind(t, err) != server.KindBusy {
		t.Fatalf("err = %v", err)
	}
	var ae *server.AskError
	errors.As(err, &ae)
	if ae.Message != server.BusyMessage {
		t.Errorf("message = %q", ae.Message)
	}
	if calls.Load() != 5 {
		t.Errorf("provider calls = %d, want 5 (1 try + 4 retries, no final call, no repair)", calls.Load())
	}
	st := log.ofType(server.EventStatus)
	if len(st) != 1 { // four retries within a second: throttled to one
		t.Fatalf("status events = %d, want 1", len(st))
	}
	sd := st[0].Data.(server.StatusData)
	if sd.Kind != server.StatusRetrying || sd.Message != "The model is busy; retrying (1 of 4)…" {
		t.Errorf("status = %+v", sd)
	}
	if d := log.ofType(server.EventDone); len(d) != 1 {
		t.Errorf("done events = %d", len(d))
	}
}

func TestRetryStatusThrottle(t *testing.T) {
	var log eventLog
	s := &retryStatus{emit: log.emit, minGap: 30 * time.Millisecond}
	s.observe(llm.RetryInfo{Attempt: 1, MaxAttempts: 4, Status: 503})
	s.observe(llm.RetryInfo{Attempt: 2, MaxAttempts: 4, Status: 503}) // dropped
	time.Sleep(40 * time.Millisecond)
	s.observe(llm.RetryInfo{Attempt: 3, MaxAttempts: 4, Reason: "timeout"})
	st := log.ofType(server.EventStatus)
	if len(st) != 2 || !s.seen() {
		t.Fatalf("status events = %d", len(st))
	}
	if m := st[1].Data.(server.StatusData).Message; m != "The model did not answer in time; retrying (3 of 4)…" {
		t.Errorf("message = %q", m)
	}
}

// hangingProvider never answers; it counts open requests and those that saw
// their request canceled.
type hangingProvider struct {
	open, canceled atomic.Int32
}

func (h *hangingProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.open.Add(1)
	defer h.open.Add(-1)
	// Like a real provider, read the request first: only then does the Go
	// server notice a client that hangs up.
	_, _ = io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
		h.canceled.Add(1)
	case <-time.After(30 * time.Second):
	}
}

// The question deadline cancels the model call in flight: Ask returns soon
// after it, with a timeout error, and no provider request stays open.
func TestServeQuestionDeadlineCancelsEverything(t *testing.T) {
	hp := &hangingProvider{}
	a, _ := providerAsker(t, hp.ServeHTTP, 200*time.Millisecond)
	var log eventLog
	start := time.Now()
	err := a.Ask(context.Background(), "How many orders?", log.emit)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Ask took %s", took)
	}
	if askKind(t, err) != server.KindTimeout {
		t.Fatalf("err = %v", err)
	}
	var ae *server.AskError
	errors.As(err, &ae)
	if !strings.Contains(ae.Message, "longer than") {
		t.Errorf("message = %q", ae.Message)
	}
	deadline := time.Now().Add(3 * time.Second)
	for hp.open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hp.open.Load() != 0 || hp.canceled.Load() == 0 {
		t.Fatalf("open provider requests = %d, canceled = %d", hp.open.Load(), hp.canceled.Load())
	}
	if d := log.ofType(server.EventDone); len(d) != 1 {
		t.Errorf("done events = %d", len(d))
	}
}

// A deadline that fires while a busy provider is being retried is a busy
// error, not a timeout.
func TestServeDeadlineDuringRetriesIsBusy(t *testing.T) {
	fastLLMRetries(t, time.Hour)
	a, _ := providerAsker(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "high demand", http.StatusServiceUnavailable)
	}, 200*time.Millisecond)
	start := time.Now()
	err := a.Ask(context.Background(), "How many orders?", func(server.Event) {})
	if askKind(t, err) != server.KindBusy || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

func TestServeFallbackFlags(t *testing.T) {
	ctx := context.Background()
	if err := runServe(ctx, serveOptions{Replay: "a.json", FallbackReplay: "b.json"}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("replay with fallback-replay: %v", err)
	}
	if err := runServe(ctx, serveOptions{QuestionTimeout: 0}); err == nil || !strings.Contains(err.Error(), "question-timeout") {
		t.Fatalf("zero question timeout: %v", err)
	}
	// A missing fallback file fails before any profile is read.
	if err := runServe(ctx, serveOptions{QuestionTimeout: time.Minute, FallbackReplay: "missing-fallback.json"}); err == nil || !strings.Contains(err.Error(), "replay file") {
		t.Fatalf("missing fallback file: %v", err)
	}
}

func TestClassifyBusyError(t *testing.T) {
	err := fmt.Errorf("agent turn 3 failed: %w", &llm.BusyError{Attempts: 5, Status: 503, Err: errors.New("HTTP 503: high demand")})
	if askKind(t, classifyAskError(err)) != server.KindBusy {
		t.Fatal("a busy provider should map to kind busy")
	}
	// bird-eval still records it as a provider failure (errored).
	if !isProviderError(err) {
		t.Fatal("busy should be a provider error for bird-eval")
	}
}
