package cli

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// AskEvent is one step of a pipeline run, sent to AskPipelineInput.OnEvent.
// It is one of AskContextEvent, AskToolEvent, AskSQLEvent, AskResultEvent or
// AskDoneEvent.
type AskEvent interface{ askEvent() }

// AskContextEvent describes the schema context sent with the question.
type AskContextEvent struct {
	Whole  bool     // true when every table was sent
	Tables []string // tables sent, lower-cased and sorted
	Tokens int      // estimated tokens of the schema context
}

// AskToolEvent is one agent tool call.
type AskToolEvent struct {
	Turn       int
	Name       string
	Input      string // short form of the call's input (at most askEventInputRunes)
	Summary    string // short result, e.g. "10 tables" or the error
	IsError    bool
	DurationMs int64
}

// AskSQLEvent is the final SQL, after the repair step.
type AskSQLEvent struct {
	SQL      string
	Repaired bool // true when the repair step changed the generated SQL
}

// AskResultEvent is the executed query's result (at most maxQueryResultRows).
type AskResultEvent struct {
	Columns   []string
	Rows      [][]string
	Truncated bool
}

// AskDoneEvent ends a run that reached the strategy, failed or not.
type AskDoneEvent struct {
	Turns        int
	ToolCalls    int
	CostUSD      float64
	InputTokens  int64 // all input tokens, cached ones included
	OutputTokens int64
	// CachedInputTokens is the part of InputTokens read from a prompt cache.
	CachedInputTokens int64
	LatencyMs         int64
}

func (AskContextEvent) askEvent() {}
func (AskToolEvent) askEvent()    {}
func (AskSQLEvent) askEvent()     {}
func (AskResultEvent) askEvent()  {}
func (AskDoneEvent) askEvent()    {}

const (
	askEventInputRunes   = 200
	askEventSummaryRunes = 160
)

// emit sends e to the hook; a nil hook does nothing.
func (in AskPipelineInput) emit(e AskEvent) {
	if in.OnEvent != nil {
		in.OnEvent(e)
	}
}

// ctx is the run's context: Ctx, or Background when nil.
func (in AskPipelineInput) ctx() context.Context {
	if in.Ctx != nil {
		return in.Ctx
	}
	return context.Background()
}

// toolInputSummary renders a tool call's input briefly: the SQL alone for
// SQL tools, otherwise compact JSON.
func toolInputSummary(in map[string]any) string {
	if len(in) == 1 {
		if s, ok := in["sql"].(string); ok {
			return clipRunes(oneLine(s), askEventInputRunes)
		}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return ""
	}
	return clipRunes(string(b), askEventInputRunes)
}

// toolResultSummary is the outcome's summary, or for an error its first line.
func toolResultSummary(out toolOutcome) string {
	if out.Summary != "" && !out.IsError {
		return out.Summary
	}
	text := strings.TrimSpace(out.Content)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	return clipRunes(text, askEventSummaryRunes)
}

// runCost is a run's cost and tokens: from the runtime's meter when there is
// one (it also counts the repair calls), never below the agent's own
// accounting.
func runCost(in AskPipelineInput, model string, gen Generation) (float64, llm.Usage) {
	cost, usage := gen.CostUSD, gen.Usage
	if in.Runtime != nil && in.Runtime.Meter != nil {
		m := in.Runtime.Meter
		mu := m.Usage()
		if mu.TotalInput()+mu.OutputTokens > 0 {
			usage = mu
		}
		mc := max(m.CostUSD(), llm.EstimateUsageCost(model, mu, false))
		cost = max(cost, mc)
	}
	return cost, usage
}
