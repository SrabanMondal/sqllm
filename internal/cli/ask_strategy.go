package cli

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// AskPipelineMode names a generation strategy used by RunAskPipeline.
type AskPipelineMode string

const (
	// AskModeLegacyAgent is the original tool-calling agent: semantic table
	// retrieval, then a loop where the model may call table-lookup tools.
	AskModeLegacyAgent AskPipelineMode = "legacy_agent"
	// AskModeLegacySingleShot does the agent's initial retrieval, then one
	// call with no tools.
	AskModeLegacySingleShot AskPipelineMode = "legacy_single_shot"
	// AskModeLegacyNoAgent sends a minimal schema overview, no retrieval.
	AskModeLegacyNoAgent AskPipelineMode = "legacy_no_agent"
	// AskModeFullSchema puts every table's full schema in one prompt, with
	// no retrieval and no tools: the standard baseline for small schemas.
	AskModeFullSchema AskPipelineMode = "full_schema"
	// AskModeRouted sends the whole schema when it fits the context budget,
	// otherwise the most relevant tables in full up to the budget; one call,
	// no tools.
	AskModeRouted AskPipelineMode = "routed"
	// AskModeAgent starts from the routed context and lets the model use
	// read-only tools (search_tables, describe_table, sample_values,
	// run_query) before it answers through submit_sql.
	AskModeAgent AskPipelineMode = "agent"

	// DefaultAskMode is used when no mode is given.
	DefaultAskMode = AskModeAgent
)

// Generation is what a strategy produces before the shared repair and
// execution steps.
type Generation struct {
	SQL             string
	Iterations      int
	RetrievedTables []string
	// ContextTokens is the estimated size of the schema context sent
	// (estimateTokens); 0 when the strategy does not report it.
	ContextTokens int
	// CostUSD and Usage are the strategy's own accounting of its model calls
	// (the agent mode fills them; 0 elsewhere).
	CostUSD float64
	Usage   llm.Usage
	// ResultChecks lists the agent's submit_sql checks that fired, then
	// "changed" or "unchanged" for the final SQL; nil when none fired.
	ResultChecks []string
}

// Strategy is one way of turning a question into SQL. Each pipeline mode is
// one Strategy; RunAskPipeline looks it up by name in the registry.
type Strategy interface {
	Name() AskPipelineMode
	Generate(in AskPipelineInput, model string, log *slog.Logger) (Generation, error)
}

// strategies is the registry of every mode RunAskPipeline can run.
var strategies = registerStrategies(
	legacyAgentStrategy{},
	legacySingleShotStrategy{},
	legacyNoAgentStrategy{},
	fullSchemaStrategy{},
	routedStrategy{},
	agentStrategy{},
)

// deprecatedModeAliases maps old mode names (still found in result files and
// records) to their current names.
var deprecatedModeAliases = map[string]AskPipelineMode{
	"full_agent":  AskModeLegacyAgent,
	"single_shot": AskModeLegacySingleShot,
	"no_agent":    AskModeLegacyNoAgent,
}

func registerStrategies(list ...Strategy) map[AskPipelineMode]Strategy {
	m := make(map[AskPipelineMode]Strategy, len(list))
	for _, s := range list {
		if _, dup := m[s.Name()]; dup {
			panic("duplicate ask strategy: " + string(s.Name()))
		}
		m[s.Name()] = s
	}
	return m
}

// canonicalModeName maps a deprecated alias to its current name and returns
// any other name unchanged (trimmed).
func canonicalModeName(s string) string {
	s = strings.TrimSpace(s)
	if m, ok := deprecatedModeAliases[s]; ok {
		return string(m)
	}
	return s
}

// AskModeNames lists the registered mode names, sorted.
func AskModeNames() []string {
	names := make([]string, 0, len(strategies))
	for name := range strategies {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return names
}

// ParseAskPipelineMode validates a mode name. Deprecated names (full_agent,
// single_shot, no_agent) are accepted and mapped to their legacy_* names.
func ParseAskPipelineMode(s string) (AskPipelineMode, error) {
	m := AskPipelineMode(canonicalModeName(s))
	if _, ok := strategies[m]; !ok {
		return "", fmt.Errorf("unknown mode %q (want one of: %s)", s, strings.Join(AskModeNames(), ", "))
	}
	return m, nil
}

// lookupStrategy resolves a mode (empty means the default) to its strategy.
func lookupStrategy(mode AskPipelineMode) (Strategy, error) {
	if strings.TrimSpace(string(mode)) == "" {
		mode = DefaultAskMode
	}
	m, err := ParseAskPipelineMode(string(mode))
	if err != nil {
		return nil, fmt.Errorf("unsupported ask pipeline mode: %w", err)
	}
	return strategies[m], nil
}

// cleanSQL removes markdown code fences a model may wrap its SQL in
// ("```sql\n...\n```", with or without a language tag) and surrounding
// whitespace. The SQL itself is left as it is.
func cleanSQL(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		rest := s[3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 && isFenceInfo(rest[:nl]) {
			// "```sql\nSELECT ..." : the first line is only the fence and its tag
			rest = rest[nl+1:]
		} else {
			// "```SELECT 1```" or "```sql SELECT 1```" on one line
			rest = strings.TrimLeft(rest, " \t")
			if word, after, ok := cutWord(rest); ok && isFenceTag(word) {
				rest = after
			}
		}
		s = strings.TrimSpace(rest)
	}
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSpace(strings.TrimSuffix(s, "```"))
	}
	return s
}

// isFenceInfo reports whether the text after an opening fence, up to the end
// of its line, is only an info string: nothing, or a known language tag. A
// first line such as "SELECT" is SQL, not a tag, and is kept.
func isFenceInfo(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || isFenceTag(s)
}

func cutWord(s string) (word, rest string, ok bool) {
	i := strings.IndexAny(s, " \t\r\n")
	if i < 0 {
		return "", s, false
	}
	return s[:i], s[i+1:], true
}

func isFenceTag(word string) bool {
	switch strings.ToLower(word) {
	case "sql", "sqlite", "sqlite3", "postgres", "postgresql", "psql", "pgsql", "plpgsql", "mysql", "tsql", "text", "plaintext":
		return true
	}
	return false
}
