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
)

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

// DoneData ends a run.
type DoneData struct {
	Turns        int     `json:"turns"`
	ToolCalls    int     `json:"tool_calls"`
	CostUSD      float64 `json:"cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	LatencyMs    int64   `json:"latency_ms"`
}

// ErrorKind classifies an error event.
type ErrorKind string

const (
	KindLimit      ErrorKind = "limit"
	KindBudget     ErrorKind = "budget"
	KindProvider   ErrorKind = "provider"
	KindQuery      ErrorKind = "query"
	KindBadRequest ErrorKind = "bad_request"
)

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
