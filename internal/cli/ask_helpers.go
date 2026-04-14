package cli

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// Context size limits.
const (
	maxFullSchemaTables = 4
	maxTotalTables      = 8
	maxAgentIterations  = 5
	fallbackThreshold   = float32(0.6)
)

// ---------- context builders ----------

// buildFullTableContext renders one table with full columns and FK details.
func buildFullTableContext(t db.TableSchema, store db.Store) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("-- Table: %s\n", t.TableName))
	if t.Intent != "" {
		b.WriteString(fmt.Sprintf("Intent: %s\n", oneLine(t.Intent)))
	}

	b.WriteString("Columns:\n")
	for _, col := range t.Columns {
		line := fmt.Sprintf("  - %s (%s)", col.Name, col.Type)
		if hint := strings.TrimSpace(col.SemanticHint); hint != "" {
			line += fmt.Sprintf(" // %s", oneLine(hint))
		}
		if col.PrimaryKey {
			line += " PK"
		}
		if col.IsForeignKey {
			line += fmt.Sprintf(" FK→%s.%s", col.RefTable, col.RefColumn)
		}
		b.WriteString(line + "\n")
	}

	if len(t.ForeignKeys) > 0 {
		b.WriteString("Foreign Keys:\n")
		for _, fk := range t.ForeignKeys {
			refIntent := "unknown"
			if ref, err := store.GetTableByName(fk.ToTable); err == nil && ref != nil && ref.Intent != "" {
				refIntent = oneLine(ref.Intent)
			}
			b.WriteString(fmt.Sprintf("  - %s → %s.%s (Intent: %s)\n", fk.FromColumn, fk.ToTable, fk.ToColumn, refIntent))
		}
	}
	return b.String()
}

// buildPartialTableContext renders one table with only name, intent, and FK table intents.
func buildPartialTableContext(t db.TableSchema, store db.Store) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("-- Table: %s\n", t.TableName))
	if t.Intent != "" {
		b.WriteString(fmt.Sprintf("Intent: %s\n", oneLine(t.Intent)))
	}

	hints := make([]string, 0, 4)
	for _, col := range t.Columns {
		hint := strings.TrimSpace(col.SemanticHint)
		if hint == "" {
			continue
		}
		hints = append(hints, fmt.Sprintf("  - %s: %s", col.Name, oneLine(hint)))
		if len(hints) >= 4 {
			break
		}
	}
	if len(hints) > 0 {
		b.WriteString("Semantic constraints:\n")
		for _, line := range hints {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}

	if len(t.ForeignKeys) > 0 {
		b.WriteString("Related tables:\n")
		for _, fk := range t.ForeignKeys {
			refIntent := ""
			if ref, err := store.GetTableByName(fk.ToTable); err == nil && ref != nil && ref.Intent != "" {
				refIntent = " — " + oneLine(ref.Intent)
			}
			b.WriteString(fmt.Sprintf("  - %s%s\n", fk.ToTable, refIntent))
		}
	}
	return b.String()
}

// buildPrompt assembles the complete user message for the LLM.
func buildPrompt(query string, fullTables, partialTables map[string]db.TableSchema, store db.Store, systemNote string) string {
	var b strings.Builder
	b.WriteString(query)

	if len(fullTables) > 0 || len(partialTables) > 0 {
		b.WriteString("\n\nRetrieved Context:\n")
		for _, t := range fullTables {
			b.WriteString(buildFullTableContext(t, store))
			b.WriteString("\n")
		}
		for name, t := range partialTables {
			if _, full := fullTables[name]; full {
				continue // already shown as full
			}
			b.WriteString(buildPartialTableContext(t, store))
			b.WriteString("\n")
		}
	}

	if systemNote != "" {
		b.WriteString("\n" + systemNote)
	}
	return b.String()
}

// ---------- tool handlers ----------

// handleFindRelevantTables processes a find_relevant_tables tool call.
// It retrieves up to 5 tables: top 2 go into fullTables, rest into partialTables.
func handleFindRelevantTables(
	arguments map[string]any,
	store db.Store,
	llmClient llm.Client,
	embeddingModel string,
	fullTables, partialTables map[string]db.TableSchema,
	log *slog.Logger,
) (newCount int, err error) {
	toolQuery, err := extractToolArg(arguments, "query")
	if err != nil {
		return 0, fmt.Errorf("invalid find_relevant_tables args: %w", err)
	}

	terms := splitToolQuery(toolQuery)
	if len(terms) == 0 {
		return 0, fmt.Errorf("tool argument query is empty")
	}

	log.Info("find_relevant_tables", "query", toolQuery, "terms", terms)

	var allMatched []db.TableSchema
	for _, term := range terms {
		matched, err := store.FindRelevantTables(term, 5, llmClient, embeddingModel)
		if err != nil {
			return 0, fmt.Errorf("vector search failed for %q: %w", term, err)
		}
		allMatched = append(allMatched, matched...)
	}

	return ingestRetrievedTables(allMatched, fullTables, partialTables), nil
}

// handleFetchTableByName processes a fetch_table_by_name tool call.
func handleFetchTableByName(
	arguments map[string]any,
	store db.Store,
	fullTables map[string]db.TableSchema,
	log *slog.Logger,
) (newCount int, err error) {
	tableName, err := extractToolArg(arguments, "table")
	if err != nil {
		return 0, fmt.Errorf("invalid fetch_table_by_name args: %w", err)
	}

	log.Info("fetch_table_by_name", "table", tableName)

	if _, exists := fullTables[tableName]; exists {
		log.Info("table already in full context, skipping", "table", tableName)
		return 0, nil
	}

	t, err := store.GetTableByName(tableName)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch table %q: %w", tableName, err)
	}
	if t == nil {
		return 0, nil
	}

	if len(fullTables) < maxFullSchemaTables {
		fullTables[t.TableName] = *t
		return 1, nil
	}
	return 0, nil
}

// handleSearchByLabel processes a search_by_label tool call.
func handleSearchByLabel(
	arguments map[string]any,
	store db.Store,
	partialTables map[string]db.TableSchema,
	fullTables map[string]db.TableSchema,
	log *slog.Logger,
) (newCount int, err error) {
	label, err := extractToolArg(arguments, "label")
	if err != nil {
		return 0, fmt.Errorf("invalid search_by_label args: %w", err)
	}

	log.Info("search_by_label", "label", label)

	tables, err := store.SearchTablesByKeyword(label)
	if err != nil {
		return 0, fmt.Errorf("keyword search failed for %q: %w", label, err)
	}

	added := 0
	for _, t := range tables {
		if totalContextSize(fullTables, partialTables) >= maxTotalTables {
			break
		}
		if _, exists := fullTables[t.TableName]; exists {
			continue
		}
		if _, exists := partialTables[t.TableName]; exists {
			continue
		}
		partialTables[t.TableName] = t
		added++
	}
	return added, nil
}

// ---------- fallback ----------

// performFallbackRetrieval retries retrieval with a lower threshold,
// then falls back to keyword matching. Returns tables and a system note.
func performFallbackRetrieval(
	query string,
	store db.Store,
	llmClient llm.Client,
	embeddingModel string,
	fullTables, partialTables map[string]db.TableSchema,
	log *slog.Logger,
) string {
	log.Info("attempting fallback retrieval", "threshold", fallbackThreshold)

	tables, err := store.FindRelevantTablesWithThreshold(query, 5, fallbackThreshold, llmClient, embeddingModel)
	if err == nil && len(tables) > 0 {
		ingestRetrievedTables(tables, fullTables, partialTables)
		return "\nSystem Note: Initial retrieval found no high-confidence matches. The context below was retrieved at a lower confidence threshold (0.6). Verify before using."
	}

	log.Info("fallback threshold retrieval empty, trying keyword match")

	// Extract simple keywords from the query for keyword matching.
	words := strings.Fields(strings.ToLower(query))
	for _, w := range words {
		if len(w) < 3 {
			continue
		}
		kw, err := store.SearchTablesByKeyword(w)
		if err != nil || len(kw) == 0 {
			continue
		}
		for _, t := range kw {
			if totalContextSize(fullTables, partialTables) >= maxTotalTables {
				break
			}
			if _, exists := fullTables[t.TableName]; !exists {
				if _, exists := partialTables[t.TableName]; !exists {
					partialTables[t.TableName] = t
				}
			}
		}
	}

	if totalContextSize(fullTables, partialTables) == 0 {
		return "\nSystem Note: No tables could be found matching this query. Try rephrasing or provide specific table names."
	}
	return "\nSystem Note: Only low-confidence keyword matches were found. Schemas may not be directly relevant."
}

// ---------- initial auto-retrieval ----------

// performInitialRetrieval does a coarse semantic search on the full query
// before the agent loop begins. Top 2 get full schema, next 3 get partial.
func performInitialRetrieval(
	query string,
	store db.Store,
	llmClient llm.Client,
	embeddingModel string,
	fullTables, partialTables map[string]db.TableSchema,
	log *slog.Logger,
) string {
	log.Info("performing initial auto-retrieval", "query", query)

	tables, err := store.FindRelevantTables(query, 5, llmClient, embeddingModel)
	if err != nil {
		log.Error("initial retrieval failed", "error", err)
		return performFallbackRetrieval(query, store, llmClient, embeddingModel, fullTables, partialTables, log)
	}

	if len(tables) == 0 {
		log.Info("initial retrieval returned no results, running fallback")
		return performFallbackRetrieval(query, store, llmClient, embeddingModel, fullTables, partialTables, log)
	}

	ingestRetrievedTables(tables, fullTables, partialTables)
	log.Info("initial retrieval complete", "full", len(fullTables), "partial", len(partialTables))
	return ""
}

// ---------- helpers ----------

// ingestRetrievedTables splits tables into full and partial buckets.
// Returns the number of newly added tables.
func ingestRetrievedTables(tables []db.TableSchema, fullTables, partialTables map[string]db.TableSchema) int {
	added := 0
	for i, t := range tables {
		if totalContextSize(fullTables, partialTables) >= maxTotalTables {
			break
		}
		if _, exists := fullTables[t.TableName]; exists {
			continue
		}
		if _, exists := partialTables[t.TableName]; exists {
			continue
		}

		if i < 2 && len(fullTables) < maxFullSchemaTables {
			fullTables[t.TableName] = t
		} else {
			partialTables[t.TableName] = t
		}
		added++
	}
	return added
}

func totalContextSize(full, partial map[string]db.TableSchema) int {
	return len(full) + len(partial)
}

// extractToolArg reads and validates a string argument from tool call args.
func extractToolArg(arguments map[string]any, key string) (string, error) {
	raw, ok := arguments[key]
	if !ok {
		return "", fmt.Errorf("missing %q", key)
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%q must be a string", key)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%q cannot be empty", key)
	}
	return s, nil
}

// toolCallKey returns a dedup key for a tool call.
func toolCallKey(name string, arguments map[string]any) string {
	var parts []string
	parts = append(parts, name)
	for k, v := range arguments {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, "|")
}

func oneLine(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
}
