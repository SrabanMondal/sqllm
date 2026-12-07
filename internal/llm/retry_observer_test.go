package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// busyProvider is an OpenAI-compatible endpoint that answers every request
// with status (a 503 "high demand" by default) and counts the requests.
func busyProvider(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"This model is currently experiencing high demand."}}`))
	}))
	t.Cleanup(ts.Close)
	return ts, &n
}

func fastRetries(t *testing.T) {
	t.Helper()
	t.Cleanup(SetRetryDelayForTesting(func(int) time.Duration { return time.Millisecond }))
}

func compatClient(ts *httptest.Server) *OpenAICompatClient {
	return &OpenAICompatClient{BaseURL: ts.URL, Model: "m", HTTPClient: ts.Client(), Meter: NewMeter(), Pacer: &Pacer{}}
}

func TestRetryObserverFiresAndBusyErrorAfterRetries(t *testing.T) {
	fastRetries(t)
	ts, calls := busyProvider(t, http.StatusServiceUnavailable)
	var seen []RetryInfo
	ctx := WithRetryObserver(context.Background(), func(ri RetryInfo) { seen = append(seen, ri) })

	_, err := ConverseWithRetry(ctx, compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)

	var busy *BusyError
	if !errors.As(err, &busy) || busy.Status != 503 || busy.Attempts != 5 || busy.Interrupted != nil {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), "LLM request failed after 4 retries") || !strings.Contains(err.Error(), "HTTP 503") {
		t.Errorf("message = %q", err.Error())
	}
	if calls.Load() != 5 {
		t.Errorf("requests = %d, want 5", calls.Load())
	}
	if len(seen) != 4 {
		t.Fatalf("observer calls = %d, want 4", len(seen))
	}
	for i, ri := range seen {
		if ri.Attempt != i+1 || ri.MaxAttempts != 4 || ri.Status != 503 || ri.Reason != "HTTP 503" || ri.Delay != time.Millisecond {
			t.Errorf("retry %d = %+v", i, ri)
		}
	}
}

func TestRetryStopsAtOnceOnNonTransientError(t *testing.T) {
	fastRetries(t)
	ts, calls := busyProvider(t, http.StatusBadRequest)
	fired := false
	ctx := WithRetryObserver(context.Background(), func(RetryInfo) { fired = true })
	_, err := ConverseWithRetry(ctx, compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
	if err == nil || IsBusy(err) || calls.Load() != 1 || fired {
		t.Fatalf("err = %v, requests = %d, observer = %t", err, calls.Load(), fired)
	}
}

func TestRetryDeadlineDuringRetriesIsBusy(t *testing.T) {
	t.Cleanup(SetRetryDelayForTesting(func(int) time.Duration { return time.Hour }))
	ts, _ := busyProvider(t, http.StatusServiceUnavailable)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ConverseWithRetry(ctx, compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || busy.Interrupted == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the backoff wait did not stop with the context")
	}
}

// WithContext carries the context, and so the observer and cancellation, to
// the calls that take none: single-turn retries and embeddings.
func TestWithContextBindsSingleTurnAndEmbed(t *testing.T) {
	fastRetries(t)
	ts, calls := busyProvider(t, http.StatusServiceUnavailable)
	c, err := NewClient(Config{Provider: ProviderOpenAI, BaseURL: ts.URL, Model: "m", HTTPClient: ts.Client(), Pacer: &Pacer{}, Meter: NewMeter()})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ctx := WithRetryObserver(context.Background(), func(RetryInfo) { n++ })
	if _, err := WithContext(ctx, c).GenerateWithRetry("", "fix this SQL"); !IsBusy(err) || n != 4 || calls.Load() != 5 {
		t.Fatalf("err = %v, observer = %d, requests = %d", err, n, calls.Load())
	}

	// An embedding call on a hanging endpoint ends with the context.
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer hang.Close()
	defer close(release)
	e, err := NewClient(Config{Provider: ProviderOpenAI, BaseURL: hang.URL, Model: "m", HTTPClient: hang.Client(), Pacer: &Pacer{}})
	if err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := WithContext(tctx, e).Embed("emb", "question"); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("embed err = %v after %s", err, time.Since(start))
	}
}
