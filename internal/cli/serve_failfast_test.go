package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/llm"
	"github.com/SrabanMondal/text2sql/internal/server"
)

// chainServer serves a chain of the given links, each a real client pointed
// at its fake provider with policy (nil: llm defaults).
func chainServer(t *testing.T, policy *llm.CallPolicy, links ...server.ChainLink) *httptest.Server {
	t.Helper()
	for i := range links {
		pa := links[i].Asker.(*pipelineAsker)
		pa.policy = policy
	}
	chain, err := server.NewChain(server.ChainConfig{Timeout: time.Minute, Links: links})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{Asker: chain, Info: staticInfo{server.Info{Database: "shop", Model: serveTestModel}}, PerIPPerHour: -1})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func countingProvider(t *testing.T, calls *atomic.Int32, status int, body string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// switchingAndDone returns the first switching message and the done event.
func switchingAndDone(t *testing.T, evs []wireEventT) (string, map[string]any) {
	t.Helper()
	msg := ""
	var done map[string]any
	for _, e := range evs {
		switch e.Type {
		case server.EventStatus:
			if e.Data["kind"] == server.StatusSwitching && msg == "" {
				msg, _ = e.Data["message"].(string)
			}
		case server.EventDone:
			done = e.Data
		case server.EventError:
			t.Fatalf("error event: %v", e.Data)
		}
	}
	return msg, done
}

// A provider that hangs 2 s, with a 200 ms call limit, is left after one
// call and the next provider answers: the visitor waits well under a second
// for the switch.
func TestServeChainHangMovesOnFast(t *testing.T) {
	var hangs, answered atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hangs.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(hang.Close)
	nim := httptest.NewServer(submitProvider(&answered))
	t.Cleanup(nim.Close)

	ts := chainServer(t, &llm.CallPolicy{Retries: 0, CallTimeout: 200 * time.Millisecond},
		server.ChainLink{Name: "nvidia", Model: "slow/model", Label: "NVIDIA", Asker: chainLinkAsker(t, "nvidia", hang.URL)},
		server.ChainLink{Name: "groq", Model: serveTestModel, Label: "Groq", Asker: chainLinkAsker(t, "groq", nim.URL)})
	start := time.Now()
	status, evs := streamAsk(t, ts, "How many orders?")
	took := time.Since(start)
	if status != 200 || took > 1500*time.Millisecond {
		t.Fatalf("status %d after %s", status, took)
	}
	msg, done := switchingAndDone(t, evs)
	if msg != "NVIDIA: no answer in time; trying Groq ("+serveTestModel+")…" {
		t.Errorf("switching = %q", msg)
	}
	if hangs.Load() != 1 || answered.Load() != 1 || done["provider"] != "groq" {
		t.Errorf("calls %d, %d; done %v", hangs.Load(), answered.Load(), done)
	}
}

// In chain mode a plain 429 gets no retry (the next provider is the retry);
// one profile still retries it 4 times.
func TestServeChainModeHasNoRetries(t *testing.T) {
	fastLLMRetries(t, time.Millisecond)
	var limited, answered atomic.Int32
	groq := countingProvider(t, &limited, 429, `{"error":{"message":"temporarily rate-limited upstream"}}`)
	nim := httptest.NewServer(submitProvider(&answered))
	t.Cleanup(nim.Close)
	ts := chainServer(t, &llm.CallPolicy{Retries: 0, CallTimeout: DefaultCallTimeout},
		server.ChainLink{Name: "openrouter", Model: "a/b:free", Label: "OpenRouter", Asker: chainLinkAsker(t, "openrouter", groq.URL)},
		server.ChainLink{Name: "nim", Model: serveTestModel, Label: "NVIDIA", Asker: chainLinkAsker(t, "nim", nim.URL)})
	_, evs := streamAsk(t, ts, "How many orders?")
	msg, _ := switchingAndDone(t, evs)
	if limited.Load() != 1 || answered.Load() != 1 || msg != "OpenRouter: rate-limited; trying NVIDIA ("+serveTestModel+")…" {
		t.Fatalf("calls %d, %d; switching %q", limited.Load(), answered.Load(), msg)
	}

	limited.Store(0)
	single := chainLinkAsker(t, "openrouter", groq.URL) // no policy: one --profile
	err := single.Ask(t.Context(), "How many orders?", func(server.Event) {})
	if askKind(t, err) != server.KindBusy || limited.Load() != 5 {
		t.Fatalf("single profile: err = %v, calls = %d (want 1 + 4 retries)", err, limited.Load())
	}
}

// A used-up quota is left after one call (even with retries allowed), named
// on the page, and the provider is skipped for the next question.
func TestServeChainQuotaSkipsProvider(t *testing.T) {
	fastLLMRetries(t, time.Millisecond)
	var quota, answered atomic.Int32
	xkiro := countingProvider(t, &quota, 429, `{"error":{"message":"You've reached today's free-model token quota.","type":"rate_limit_error","code":"free_token_quota_exceeded"}}`)
	nim := httptest.NewServer(submitProvider(&answered))
	t.Cleanup(nim.Close)
	ts := chainServer(t, &llm.CallPolicy{Retries: 2},
		server.ChainLink{Name: "xkiro", Model: "x/m", Label: "xKiro", Asker: chainLinkAsker(t, "xkiro", xkiro.URL)},
		server.ChainLink{Name: "nim", Model: "google/gemma-4-31b-it:free", Label: "NVIDIA", Asker: chainLinkAsker(t, "nim", nim.URL)})
	_, evs := streamAsk(t, ts, "How many orders?")
	msg, _ := switchingAndDone(t, evs)
	if quota.Load() != 1 || msg != "xKiro: daily quota used; trying NVIDIA (gemma-4-31b-it)…" {
		t.Fatalf("quota calls %d; switching %q", quota.Load(), msg)
	}
	_, evs = streamAsk(t, ts, "How many orders?")
	if msg, _ := switchingAndDone(t, evs); quota.Load() != 1 || msg != "" || answered.Load() != 2 {
		t.Fatalf("second question: quota calls %d, switching %q, answered %d", quota.Load(), msg, answered.Load())
	}
}

// The pipeline adapter maps refusals to safe errors; bird-eval still records
// them, and call timeouts, as errored.
func TestUnavailableClassification(t *testing.T) {
	quota := &llm.UnavailableError{Reason: llm.UnavailableQuota, Status: 429, Err: errors.New("LLM API request failed: HTTP 429: quota")}
	wrapped := errors.Join(errors.New("agent turn 1 failed"), quota)
	if askKind(t, classifyAskError(wrapped)) != server.KindBusy {
		t.Error("quota should be busy (so a recorded answer may stand in)")
	}
	var ae *server.AskError
	errors.As(classifyAskError(wrapped), &ae)
	if ae.Message != QuotaMessage || strings.Contains(ae.Message, "HTTP") {
		t.Errorf("message = %q", ae.Message)
	}
	tooLarge := &llm.UnavailableError{Reason: llm.UnavailableTooLarge, Status: 413, Err: errors.New("x")}
	if askKind(t, classifyAskError(tooLarge)) != server.KindProvider {
		t.Error("too large should be a provider error")
	}
	for _, err := range []error{
		wrapped,
		&llm.UnavailableError{Reason: llm.UnavailableAuth, Status: 401, Err: errors.New("bad key")},
		&llm.BusyError{Attempts: 1, Reason: "timeout", Err: errors.New("context deadline exceeded"), CallTimeout: time.Second},
	} {
		if !isProviderError(err) {
			t.Errorf("bird-eval would not mark %v as errored", err)
		}
	}
}
