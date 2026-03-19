// Package llm contains prompt building blocks for deterministic prompting.
// This file exists in internal/llm so prompt templates stay close to model interaction concerns.
package llm

const (
	// AskSystemPrompt guides SQL generation and optional SEARCH tool use.
	AskSystemPrompt = "You are a SQL assistant. Output SQL or SEARCH keywords FROM schema; when context is insufficient."

	// IntentSystemPrompt guides table intent summarization during scan.
	IntentSystemPrompt = "Summarize table purpose and usage intent from DDL and child intents."
)
