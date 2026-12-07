package llm

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Reasons of an UnavailableError.
const (
	// UnavailableQuota: the account's quota or credit is used up (HTTP 402,
	// or a 429 that says so or is marked not retryable).
	UnavailableQuota = "quota"
	// UnavailableTooLarge: the request is too large for the provider or its
	// tier (HTTP 413, or a 400 about context length).
	UnavailableTooLarge = "too_large"
	// UnavailableAuth: the key is missing, wrong or not allowed (401, 403).
	UnavailableAuth = "auth"
	// UnavailableBadRequest: the provider refused the request as it is (400).
	UnavailableBadRequest = "bad_request"
	// UnavailableNotFound: the endpoint or model does not exist (404).
	UnavailableNotFound = "not_found"
)

// UnavailableError is a model call the provider will not take however often
// it is sent: it is returned after one call, with no retry. Callers should go
// to another provider rather than call this one again soon.
type UnavailableError struct {
	// Reason is one of the Unavailable* codes.
	Reason string
	// Status is the provider's HTTP status.
	Status int
	// Err is the provider error.
	Err error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("LLM provider cannot take the request (%s): %v", e.Reason, e.Err)
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// ProviderReason returns Reason.
func (e *UnavailableError) ProviderReason() string { return e.Reason }

// IsUnavailable reports whether err is or wraps an *UnavailableError.
func IsUnavailable(err error) bool {
	var u *UnavailableError
	return errors.As(err, &u)
}

var (
	notRetryableRe = regexp.MustCompile(`"retryable"\s*:\s*false`)
	tooLongHints   = []string{"context length", "context_length", "too large", "too long", "maximum context", "reduce the length"}
)

// unavailableError classifies a provider error that no retry can fix, or
// returns nil. It reads the full response body when err is an *HTTPError
// (the error text keeps only its start), else the error text.
func unavailableError(err error) *UnavailableError {
	status, body := 0, ""
	var he *HTTPError
	if errors.As(err, &he) {
		status, body = he.Status, he.body
	} else {
		status, body = httpStatusOf(err), err.Error()
	}
	if status == 0 {
		return nil
	}
	lower := strings.ToLower(body)
	reason := ""
	switch {
	case status == 413:
		reason = UnavailableTooLarge
	case status == 401 || status == 403:
		reason = UnavailableAuth
	case status == 402:
		reason = UnavailableQuota
	case status == 429 && (strings.Contains(lower, "quota") || notRetryableRe.MatchString(lower)):
		reason = UnavailableQuota
	case status == 400:
		reason = UnavailableBadRequest
		for _, h := range tooLongHints {
			if strings.Contains(lower, h) {
				reason = UnavailableTooLarge
				break
			}
		}
	case status == 404:
		reason = UnavailableNotFound
	}
	if reason == "" {
		return nil
	}
	return &UnavailableError{Reason: reason, Status: status, Err: err}
}
