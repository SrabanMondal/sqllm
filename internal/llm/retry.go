package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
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

func generateWithRetry(
	provider string,
	log *slog.Logger,
	run func() (*LLMResponse, error),
) (*LLMResponse, error) {
	return withRetry(context.Background(), provider, log, run)
}

// withRetry runs run until it succeeds, fails with a non-transient error, or
// maxLLMGenerateRetries retries are used. A done ctx ends the wait early.
func withRetry[T any](
	ctx context.Context,
	provider string,
	log *slog.Logger,
	run func() (T, error),
) (T, error) {
	var zero T
	var lastErr error
	logger := resolveLogger(log)

	for attempt := 0; attempt <= maxLLMGenerateRetries; attempt++ {
		resp, err := run()
		if err == nil {
			return resp, nil
		}
		lastErr = err

		if !isTransientLLMError(err) || ctx.Err() != nil {
			return zero, err
		}

		if attempt == maxLLMGenerateRetries {
			break
		}

		delay := retryDelay(attempt)
		logger.Warn(
			"transient LLM error; retrying",
			"provider", provider,
			"attempt", attempt+1,
			"max_retries", maxLLMGenerateRetries,
			"delay_ms", delay.Milliseconds(),
			"error", err,
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, fmt.Errorf("LLM request canceled while retrying: %w (last error: %v)", ctx.Err(), lastErr)
		case <-timer.C:
		}
	}

	return zero, fmt.Errorf("LLM request failed after %d retries: %w", maxLLMGenerateRetries, lastErr)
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
