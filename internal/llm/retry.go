package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxLLMGenerateRetries = 4
	baseRetryDelay        = 500 * time.Millisecond
	maxRetryDelay         = 4 * time.Second
	retryJitterFraction   = 0.20
)

// retryDelay is the backoff before retry attempt+1; tests shorten it.
var retryDelay = computeRetryDelay

// SetRetryDelayForTesting replaces the backoff (attempt is 0-based) and
// returns a function that restores the real one. Tests only.
func SetRetryDelayForTesting(f func(attempt int) time.Duration) (restore func()) {
	old := retryDelay
	retryDelay = f
	return func() { retryDelay = old }
}

// RetryInfo describes one retry that is about to happen after a transient
// provider error.
type RetryInfo struct {
	// Attempt is the number of the retry about to start (1-based) and
	// MaxAttempts the number of retries allowed after the first try.
	Attempt     int
	MaxAttempts int
	// Delay is the wait before the retry.
	Delay time.Duration
	// Status is the provider's HTTP status, or 0 when not known (network
	// error, timeout).
	Status int
	// Reason is a short, safe description: "HTTP 503", "timeout", ...
	Reason string
}

type retryObserverKey struct{}

// WithRetryObserver returns a context whose model calls report each retry to
// fn (called before the backoff wait, on the caller's goroutine). It reaches
// every retrying call made with the context: Converse, and the single-turn
// and embedding calls of a client bound with WithContext.
func WithRetryObserver(ctx context.Context, fn func(RetryInfo)) context.Context {
	return context.WithValue(ctx, retryObserverKey{}, fn)
}

func retryObserver(ctx context.Context) func(RetryInfo) {
	fn, _ := ctx.Value(retryObserverKey{}).(func(RetryInfo))
	return fn
}

// DefaultRetries is the retries of a transient failure when the context sets
// no CallPolicy.
const DefaultRetries = maxLLMGenerateRetries

// CallPolicy sets how the model calls made with a context retry and how long
// each may take. A context without one gets the default: maxLLMGenerateRetries
// retries with backoff and no per-call limit.
type CallPolicy struct {
	// Retries is the number of retries after a transient failure (0: none,
	// the first failure ends the call as a *BusyError).
	Retries int
	// CallTimeout bounds each HTTP call (0: none). A call that runs out of it
	// is not retried: it ends as a *BusyError whose CallTimeout is set.
	CallTimeout time.Duration
}

type callPolicyKey struct{}

// WithCallPolicy returns a context whose model calls follow p: Converse, the
// single-turn calls of a client bound with WithContext, and embeddings (which
// take only the time limit). It is per request, so concurrent questions with
// different policies do not mix.
func WithCallPolicy(ctx context.Context, p CallPolicy) context.Context {
	return context.WithValue(ctx, callPolicyKey{}, p)
}

func callPolicyOf(ctx context.Context) (CallPolicy, bool) {
	p, ok := ctx.Value(callPolicyKey{}).(CallPolicy)
	return p, ok
}

// callContext bounds one call by the policy's time limit, if any.
func callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p, ok := callPolicyOf(ctx); ok && p.CallTimeout > 0 {
		return context.WithTimeout(ctx, p.CallTimeout)
	}
	return ctx, func() {}
}

// BusyError is a model call that kept failing with transient provider errors
// (HTTP 429 or 5xx, timeouts, dropped connections): its retries were used
// up, its context ended while it was still retrying, or one call ran out of
// the CallPolicy's time limit. Callers should stop rather than make more
// calls to the same provider.
type BusyError struct {
	// Attempts is the number of calls made.
	Attempts int
	// Status is the last HTTP status, or 0 when not known.
	Status int
	// Reason is a short description of the last failure.
	Reason string
	// Err is the last provider error.
	Err error
	// Interrupted is the context's error when the context ended during the
	// retries; nil when the retries were used up.
	Interrupted error
	// CallTimeout is set when a call ran out of the CallPolicy's time limit
	// (this long) with no answer.
	CallTimeout time.Duration
}

func (e *BusyError) Error() string {
	if e.CallTimeout > 0 {
		return fmt.Sprintf("LLM request timed out: no answer within %s (call %d): %v", e.CallTimeout, e.Attempts, e.Err)
	}
	if e.Interrupted != nil {
		return fmt.Sprintf("LLM request canceled while retrying: %v (last error: %v)", e.Interrupted, e.Err)
	}
	return fmt.Sprintf("LLM request failed after %d retries: %v", e.Attempts-1, e.Err)
}

// Unwrap exposes both the provider error and the context error, so
// errors.Is(err, context.DeadlineExceeded) still works.
func (e *BusyError) Unwrap() []error {
	if e.Interrupted != nil {
		return []error{e.Err, e.Interrupted}
	}
	return []error{e.Err}
}

// IsBusy reports whether err is or wraps a *BusyError.
func IsBusy(err error) bool {
	var b *BusyError
	return errors.As(err, &b)
}

// ProviderReason is a short code for why the provider could not answer:
// "timeout" (no answer in time), "rate_limited" (HTTP 429) or "busy".
func (e *BusyError) ProviderReason() string {
	switch {
	case e.CallTimeout > 0 || e.Reason == "timeout":
		return "timeout"
	case e.Status == 429:
		return "rate_limited"
	}
	return "busy"
}

func generateWithRetry(
	provider string,
	log *slog.Logger,
	run func() (*LLMResponse, error),
) (*LLMResponse, error) {
	return withRetry(context.Background(), provider, log, func(context.Context) (*LLMResponse, error) { return run() })
}

// withRetry runs run until it succeeds, fails with a non-transient error, or
// its retries are used (maxLLMGenerateRetries, or the CallPolicy's in ctx).
// Each call gets the context run is passed, bounded by the CallPolicy's time
// limit. A done ctx ends the wait early. Used-up retries, a ctx that ends
// after a transient failure, and a call that runs out of its time limit give
// a *BusyError; a request the provider will not take however often it is
// sent (quota used up, too large, bad key, ...) gives an *UnavailableError at
// once. The retry observer in ctx, if any, hears of each retry.
func withRetry[T any](
	ctx context.Context,
	provider string,
	log *slog.Logger,
	run func(context.Context) (T, error),
) (T, error) {
	var zero T
	var lastErr error
	logger := resolveLogger(log)
	observe := retryObserver(ctx)
	maxRetries := maxLLMGenerateRetries
	policy, custom := callPolicyOf(ctx)
	if custom {
		maxRetries = max(policy.Retries, 0)
	}
	busy := func(attempts int, interrupted error) error {
		return &BusyError{Attempts: attempts, Status: httpStatusOf(lastErr), Reason: retryReason(lastErr), Err: lastErr, Interrupted: interrupted}
	}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		cctx, cancel := callContext(ctx)
		resp, err := run(cctx)
		timedOut := err != nil && cctx.Err() != nil && ctx.Err() == nil
		cancel()
		if err == nil {
			return resp, nil
		}

		if ctx.Err() != nil {
			// A call cut off by the context after earlier transient
			// failures is still a busy provider.
			if attempt > 0 {
				return zero, busy(attempt+1, ctx.Err())
			}
			return zero, err
		}
		if timedOut {
			logger.Warn("LLM call ran out of its time limit; not retried", "provider", provider, "limit", policy.CallTimeout)
			return zero, &BusyError{Attempts: attempt + 1, Reason: "timeout", Err: err, CallTimeout: policy.CallTimeout}
		}
		if u := unavailableError(err); u != nil {
			logger.Warn("LLM provider cannot take the request; not retried", "provider", provider, "reason", u.Reason, "status", u.Status)
			return zero, u
		}
		if !isTransientLLMError(err) {
			return zero, err
		}
		lastErr = err

		if attempt == maxRetries {
			break
		}

		delay := retryDelay(attempt)
		logger.Warn(
			"transient LLM error; retrying",
			"provider", provider,
			"attempt", attempt+1,
			"max_retries", maxRetries,
			"delay_ms", delay.Milliseconds(),
			"error", err,
		)
		if observe != nil {
			observe(RetryInfo{
				Attempt: attempt + 1, MaxAttempts: maxRetries, Delay: delay,
				Status: httpStatusOf(err), Reason: retryReason(err),
			})
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, busy(attempt+1, ctx.Err())
		case <-timer.C:
		}
	}

	return zero, busy(maxRetries+1, nil)
}

var httpStatusRe = regexp.MustCompile(`(?i)\bhttp (\d{3})\b`)

// httpStatusOf finds the HTTP status in a provider error ("HTTP 503: ..."),
// or returns 0.
func httpStatusOf(err error) int {
	if err == nil {
		return 0
	}
	if m := httpStatusRe.FindStringSubmatch(err.Error()); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// retryReason is a short, safe description of a transient error.
func retryReason(err error) string {
	if err == nil {
		return ""
	}
	if s := httpStatusOf(err); s != 0 {
		return "HTTP " + strconv.Itoa(s)
	}
	var netErr net.Error
	msg := strings.ToLower(err.Error())
	if (errors.As(err, &netErr) && netErr.Timeout()) || strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") {
		return "timeout"
	}
	if strings.Contains(msg, "rate limit") || strings.Contains(msg, "too many requests") {
		return "rate limited"
	}
	if strings.Contains(msg, "overloaded") {
		return "overloaded"
	}
	return "network error"
}

func computeRetryDelay(attempt int) time.Duration {
	delay := baseRetryDelay << attempt
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}

	jitterRange := int64(float64(delay) * retryJitterFraction)
	if jitterRange <= 0 {
		return delay
	}

	jitter := rand.Int63n(2*jitterRange+1) - jitterRange
	jittered := int64(delay) + jitter
	if jittered < int64(100*time.Millisecond) {
		jittered = int64(100 * time.Millisecond)
	}
	return time.Duration(jittered)
}

func isTransientLLMError(err error) bool {
	if err == nil {
		return false
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return true
		}
	}

	msg := strings.ToLower(err.Error())

	// Router replies that no configured provider serves the model, or that
	// the model id is unknown: retrying cannot help.
	if strings.Contains(msg, "no candidate model") || strings.Contains(msg, "not in the catalog") {
		return false
	}

	if strings.Contains(msg, "http 429") {
		return true
	}

	for code := 500; code <= 599; code++ {
		if strings.Contains(msg, fmt.Sprintf("http %d", code)) {
			return true
		}
	}

	transientHints := []string{
		"rate limit",
		"too many requests",
		"temporarily unavailable",
		"service unavailable",
		"bad gateway",
		"gateway timeout",
		"timeout",
		"connection reset",
		"connection refused",
		"broken pipe",
		"unexpected eof",
		"eof",
		"overloaded",
		"try again",
	}
	for _, hint := range transientHints {
		if strings.Contains(msg, hint) {
			return true
		}
	}

	return false
}
