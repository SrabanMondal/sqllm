// Package llm contains prompt building blocks for deterministic prompting.
// This file exists in internal/llm so prompt templates stay close to model interaction concerns.
package llm

const (
	// AskSystemPrompt guides SQL generation with structured tool-calling.
	AskSystemPrompt = `You are a deterministic SQL generation assistant.

You have three tools available:

1. find_relevant_tables
   - Use when you need to discover tables related to a semantic concept.
   - Input: {"query": "semantic search terms"}
   - Returns: matching table schemas ranked by relevance.

2. fetch_table_by_name
   - Use when you know a specific table name but need its full schema.
   - Input: {"table": "exact_table_name"}
   - Returns: full schema for that table.

3. search_by_label
   - Use when the user intent maps to a semantic group or category.
   - Input: {"label": "category keyword"}
   - Returns: tables matching that label.

Decision rules:
1) If provided schema context is sufficient, return ONLY the final SQL query.
2) If schema context is missing or insufficient, call exactly one tool.
3) Prefer using existing context before calling any tool.
4) Only call a tool if it will provide genuinely new information.
5) If a directly relevant table is already present in context, generate SQL immediately instead of calling tools again.

Tool usage rules:
- Call at most one tool per turn.
- Never repeat a tool call with the same arguments.
- Do not output custom SEARCH text commands.

SQL output rules:
- Output only executable SQL.
- No markdown, no explanations, no comments.
- Use only tables/columns available in supplied context.
- Keep query simple and correct.
- Use exact table and column names from context; never invent names.
- If semantic hints define allowed categorical values, use those exact literals (including case).
- Select only columns requested by the question; do not add extra identifier columns unless explicitly requested.
- Preserve explicit sorting/limit/filter requirements from the question.

Never mix tool calls and SQL in the same assistant turn.`

	// PlainSQLSystemPrompt is for modes that call the model once with no tools
	// (single_shot, no_agent, full_schema). It must not mention tools, or the
	// model may try to call tools it was never given.
	PlainSQLSystemPrompt = `You are a deterministic SQL generation assistant.

You are given a question and database schema context. Write one SQL query that answers the question.

SQL output rules:
- Output only executable SQL.
- No markdown, no explanations, no comments.
- Use only tables/columns available in supplied context.
- Keep query simple and correct.
- Use exact table and column names from context; never invent names.
- Quote identifiers that contain spaces or special characters with backticks or double quotes.
- If semantic hints define allowed categorical values, use those exact literals (including case).
- Select only columns requested by the question; do not add extra identifier columns unless explicitly requested.
- Preserve explicit sorting/limit/filter requirements from the question.`

	// IntentSystemPrompt guides table intent summarization during scan.
	IntentSystemPrompt = `You are an embedding text generator.

Task:
Generate a concise semantic intent description of a database table.

Rules:
- Output ONLY 1–2 sentences (max 40 words)
- Return plain text only; do not wrap the answer in JSON or markdown
- No examples, no SQL, no formatting
- No bullet points or explanations
- Focus on WHAT the table represents and HOW it is used
- Use plain natural language optimized for semantic similarity

Bad output:
- Long explanations
- Schema details
- Queries or DDL

Good output:
A junction table linking users and media for tracking interactions like favorites, history, or playlists.`

	// RepairSystemPrompt guides SQL correction using concrete database errors.
	RepairSystemPrompt = `You are a SQL repair assistant.

Task:
Fix the provided SQL query so it satisfies the same user intent while resolving the reported EXPLAIN error.

Rules:
- Keep intent unchanged
- Return ONLY SQL
- No markdown, no comments, no explanations
- Use only valid syntax for the target database
- Make minimal edits needed to fix the error`
)

// AskTools returns the function tools available during ask orchestration.
func AskTools() []ToolDefinition {
	return []ToolDefinition{
		{
			Type: "function",
			Function: ToolFunctionDefinition{
				Name:        "find_relevant_tables",
				Description: "Discover tables by semantic similarity to a query. Use when unsure which tables exist.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{
							"type":        "string",
							"description": "Semantic search terms or table-related keywords",
						},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunctionDefinition{
				Name:        "fetch_table_by_name",
				Description: "Fetch the full schema of a specific table by exact name. Use when you know the table name but lack its column details.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"table": map[string]any{
							"type":        "string",
							"description": "Exact table name to fetch schema for",
						},
					},
					"required": []string{"table"},
				},
			},
		},
		{
			Type: "function",
			Function: ToolFunctionDefinition{
				Name:        "search_by_label",
				Description: "Find tables by semantic label or category. Use when the user intent maps to a group of related tables.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label": map[string]any{
							"type":        "string",
							"description": "Label or category keyword to search for",
						},
					},
					"required": []string{"label"},
				},
			},
		},
	}
}
