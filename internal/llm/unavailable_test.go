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

// replyProvider is an OpenAI-compatible endpoint that answers every request
// with status and body, counting the requests.
func replyProvider(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, &n
}

// Each class no retry can fix fails after one HTTP call, through the real
// client and the default retry path (4 retries), with its reason.
func TestUnavailableClassesFailWithOneCall(t *testing.T) {
	fastRetries(t)
	longPad := strings.Repeat("x", 400) // pushes "retryable" past the 300-char error text
	for name, c := range map[string]struct {
		status int
		body   string
		reason string
	}{
		"xkiro quota":        {429, `{"error":{"message":"You've reached today's free-model token quota.","type":"rate_limit_error","code":"free_token_quota_exceeded"}}`, UnavailableQuota},
		"insufficient quota": {429, `{"error":{"code":"insufficient_quota","message":"You exceeded your current plan."}}`, UnavailableQuota},
		"orca not retryable": {429, `{"error":{"message":"free tier limited ` + longPad + `","code":"free_rate_limited","metadata":{"retryable":false}}}`, UnavailableQuota},
		"payment required":   {402, `{"error":{"message":"Insufficient credits"}}`, UnavailableQuota},
		"groq too large":     {413, `{"error":{"message":"Request too large for model on tier free"}}`, UnavailableTooLarge},
		"context length":     {400, `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`, UnavailableTooLarge},
		"bad key":            {401, `{"error":{"message":"Invalid API key"}}`, UnavailableAuth},
		"forbidden":          {403, `{"error":{"message":"not allowed"}}`, UnavailableAuth},
		"bad request":        {400, `{"error":{"message":"tools are not supported"}}`, UnavailableBadRequest},
		"not found":          {404, `{"error":{"message":"model not found"}}`, UnavailableNotFound},
	} {
		ts, calls := replyProvider(t, c.status, c.body)
		fired := false
		ctx := WithRetryObserver(context.Background(), func(RetryInfo) { fired = true })
		_, err := ConverseWithRetry(ctx, compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
		var u *UnavailableError
		if !errors.As(err, &u) || u.Reason != c.reason || u.Status != c.status {
			t.Errorf("%s: err = %v, want reason %s", name, err, c.reason)
			continue
		}
		if calls.Load() != 1 || fired || IsBusy(err) {
			t.Errorf("%s: requests = %d, observer = %t: want one call, no retry", name, calls.Load(), fired)
		}
		if u.ProviderReason() != c.reason || !strings.Contains(err.Error(), "LLM API request failed") {
			t.Errorf("%s: reason %q, message %q", name, u.ProviderReason(), err.Error())
		}
	}
}

// Plain 429 and 503 stay transient: retried, then busy.
func TestPlainRateLimitStaysTransient(t *testing.T) {
	fastRetries(t)
	for _, c := range []struct {
		status int
		body   string
	}{
		{429, `{"error":{"message":"temporarily rate-limited upstream"}}`},
		{503, `{"error":{"message":"router policy class queue max_wait_ms limit reached"}}`},
	} {
		ts, calls := replyProvider(t, c.status, c.body)
		_, err := ConverseWithRetry(context.Background(), compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
		if !IsBusy(err) || IsUnavailable(err) || calls.Load() != 5 {
			t.Errorf("%d: err = %v, requests = %d", c.status, err, calls.Load())
		}
	}
}

// A CallPolicy with no retries ends a transient failure after one call; its
// time limit ends a hanging call as busy, not retried.
func TestCallPolicyRetriesAndTimeLimit(t *testing.T) {
	fastRetries(t)
	ts, calls := replyProvider(t, 429, `{"error":{"message":"Rate limit reached"}}`)
	ctx := WithCallPolicy(context.Background(), CallPolicy{Retries: 0})
	_, err := ConverseWithRetry(ctx, compatClient(ts), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
	var busy *BusyError
	if !errors.As(err, &busy) || calls.Load() != 1 || busy.ProviderReason() != "rate_limited" {
		t.Fatalf("no retries: err = %v, requests = %d", err, calls.Load())
	}

	var hangs atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hangs.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer hang.Close()
	ctx = WithCallPolicy(context.Background(), CallPolicy{Retries: 4, CallTimeout: 100 * time.Millisecond})
	start := time.Now()
	_, err = ConverseWithRetry(ctx, compatClient(hang), ConverseRequest{Messages: []Message{UserText("hi")}}, nil)
	if !errors.As(err, &busy) || busy.CallTimeout != 100*time.Millisecond || busy.ProviderReason() != "timeout" {
		t.Fatalf("hang: err = %v", err)
	}
	if hangs.Load() != 1 || time.Since(start) > time.Second {
		t.Fatalf("hang: requests = %d after %s: want one call, cut at the limit", hangs.Load(), time.Since(start))
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("hang: message %q", err.Error())
	}
}
