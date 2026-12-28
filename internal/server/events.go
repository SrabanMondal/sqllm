package server

import (
	"errors"
	"regexp"
	"strings"
)

// Event types, one SSE "event:" name each.
const (
	EventContext = "context"
	EventTool    = "tool"
	EventSQL     = "sql"
	EventResult  = "result"
	EventPresent = "present"
	EventDone    = "done"
	EventError   = "error"
	// EventStatus is a note about the run itself, not a step of the agent:
	// the model is being retried, or a recorded answer stands in.
	EventStatus = "status"
)

// Status kinds.
const (
	// StatusRetrying: the model provider failed for a passing reason and the
	// call is being retried.
	StatusRetrying = "retrying"
	// StatusFallback: the live model cannot answer, so a recorded answer
	// follows.
	StatusFallback = "fallback"
	// StatusSwitching: one model provider of a Chain failed before any SQL
	// was sent, so the question starts again on the next one.
	StatusSwitching = "switching"
)

// StatusData is a status event's payload; Message is safe to show.
type StatusData struct {
	Message string `json:"message"`
	Kind    string `json:"kind"`
}

// Event is one step sent to the client: Type is the SSE event name and Data
// is marshalled as the JSON "data:" line.
type Event struct {
	Type string
	Data any
}

// ContextData is the schema context sent with the question.
type ContextData struct {
	Mode   string   `json:"mode"` // "whole" or "routed"
	Tables []string `json:"tables"`
	Tokens int      `json:"tokens"`
}

// ToolData is one agent tool call.
type ToolData struct {
	Turn    int    `json:"turn"`
	Name    string `json:"name"`
	Input   string `json:"input"`
	Summary string `json:"summary"`
	Error   bool   `json:"error"`
	Ms      int64  `json:"ms"`
}

// SQLData is the final SQL.
type SQLData struct {
	SQL      string `json:"sql"`
	Repaired bool   `json:"repaired"`
}

// ResultData is the query result, at most 100 rows.
type ResultData struct {
	Columns   []string   `json:"columns"`
	Rows      [][]string `json:"rows"`
	Truncated bool       `json:"truncated"`
}

// addSpend adds the tokens and costs of d to t. A run that used no tokens
// leaves the list cost as it is.
func (t *DoneData) addSpend(d DoneData) {
	tUsed, dUsed := t.InputTokens+t.OutputTokens > 0, d.InputTokens+d.OutputTokens > 0
	switch {
	case dUsed && !tUsed:
		t.ListCostUSD = d.ListCostUSD
	case dUsed && t.ListCostUSD != nil && d.ListCostUSD != nil:
		sum := *t.ListCostUSD + *d.ListCostUSD
		t.ListCostUSD = &sum
	case dUsed:
		t.ListCostUSD = nil
	}
	t.CostUSD += d.CostUSD
	t.InputTokens += d.InputTokens
	t.CachedInputTokens += d.CachedInputTokens
	t.OutputTokens += d.OutputTokens
}

// DoneData ends a run.
type DoneData struct {
	Turns        int     `json:"turns"`
	ToolCalls    int     `json:"tool_calls"`
	CostUSD      float64 `json:"cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	// CachedInputTokens is the part of InputTokens read from the provider's
	// prompt cache.
	CachedInputTokens int64 `json:"cached_input_tokens"`
	// ListCostUSD is what the tokens would cost at the models' paid list
	// prices; nil when a model that was used has no list price.
	ListCostUSD *float64 `json:"list_cost_usd,omitempty"`
	LatencyMs   int64    `json:"latency_ms"`
	// Provider is the profile name of the model provider that answered (the
	// last one tried when none did) and Model its model id.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// ErrorKind classifies an error event.
type ErrorKind string

const (
	KindLimit      ErrorKind = "limit"
	KindBudget     ErrorKind = "budget"
	KindProvider   ErrorKind = "provider"
	KindQuery      ErrorKind = "query"
	KindBadRequest ErrorKind = "bad_request"
	// KindBusy: the model provider keeps failing for a passing reason (high
	// demand, rate limits, timeouts).
	KindBusy ErrorKind = "busy"
	// KindTimeout: the question ran past its deadline for another reason.
	KindTimeout ErrorKind = "timeout"
)

// BusyMessage is the message of a busy error.
const BusyMessage = "The model is busy right now (high demand at the provider). Try again in a minute, or pick a recorded example."

// ErrorData is an error event's payload; Message is safe to show.
type ErrorData struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`
}

// AskError is an error an Asker returns with a kind and a message that is
// safe to show; Cause is logged, never sent.
type AskError struct {
	Kind    ErrorKind
	Message string
	Cause   error
}

func (e *AskError) Error() string {
	if e.Cause != nil {
		return string(e.Kind) + ": " + e.Message + ": " + e.Cause.Error()
	}
	return string(e.Kind) + ": " + e.Message
}

func (e *AskError) Unwrap() error { return e.Cause }

// NewError builds an AskError.
func NewError(kind ErrorKind, message string, cause error) error {
	return &AskError{Kind: kind, Message: message, Cause: cause}
}

const genericProviderMessage = "The model could not answer this question right now. Please try again."

// publicError turns any error into an error event's payload. Errors that are
// not AskError get a generic provider message: their text may hold keys,
// paths or provider details.
func publicError(err error) ErrorData {
	var ae *AskError
	if errors.As(err, &ae) {
		msg := SafeMessage(ae.Message)
		if msg == "" {
			msg = genericProviderMessage
		}
		return ErrorData{Kind: ae.Kind, Message: msg}
	}
	return ErrorData{Kind: KindProvider, Message: genericProviderMessage}
}

var (
	winPathRe  = regexp.MustCompile(`[A-Za-z]:[\\/][^\s"']*`)
	unixPathRe = regexp.MustCompile(`(^|[\s"'(=])/[^\s"']*/[^\s"']*`)
	secretRe   = regexp.MustCompile(`(?i)\b(sk|key|token|bearer)[-_ ]?[A-Za-z0-9_\-]{12,}`)
)

// SafeMessage strips file paths and key-like strings from a message and
// clips it to one short line.
func SafeMessage(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = winPathRe.ReplaceAllString(s, "[path]")
	s = unixPathRe.ReplaceAllString(s, "$1[path]")
	s = secretRe.ReplaceAllString(s, "[hidden]")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
