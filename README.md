# sqllm

`sqllm` is a local, schema-aware Text-to-SQL CLI.

It scans your database schema, stores structured metadata in a local SQLite cache, enriches it with semantic intents using Ollama, and generates SQL from natural language prompts.

## Project Overview

Writing SQL from plain English is easy when the model knows your schema. `sqllm` solves this by building a local schema index (`~/.sqllm/schema.db`) and retrieving relevant tables at query time.

The current implementation focuses on:

- local-first execution
- deterministic command-line workflows
- incremental schema scanning
- interactive schema metadata editing
- tool-calling retrieval flow for SQL generation

## Features

- Incremental schema scan for Postgres and SQLite (new/updated/deleted table detection)
- Local schema cache in SQLite (`tables`, `columns`, `relationships`)
- Per-table schema hashing for change detection
- Intent enrichment with JSON-validated confidence (`GenerateIntent`)
- Binary embedding storage (BLOB, little-endian `[]float32`)
- Interactive table browsing with promptui
- Interactive metadata editor for:
  - table label
  - column semantic hints
  - table intent
- Automatic embedding regeneration when intent changes via metadata editor
- Tool-calling ask flow via Ollama `/api/chat` with `find_relevant_tables`
- Vector search with SQL path + in-memory cosine fallback

## Installation

## Prerequisites

- Go (as defined by `go.mod`)
- Ollama running locally
- Models pulled in Ollama (for example intent/sql/embedding models used in your config)

## Build

```bash
go mod tidy
go build -o sqllm ./cmd/sqllm
```

On Windows:

```powershell
go mod tidy
go build -o sqllm.exe ./cmd/sqllm
```

You can also run directly:

```bash
go run ./cmd/sqllm
```

## Usage

### 1. Configure

```bash
sqllm config set \
  --db-url "postgres://user:pass@localhost:5432/mydb?sslmode=disable" \
  --ollama-url "http://localhost:11434" \
  --intent-model "llama3.1" \
  --sql-model "qwen3:0.5b" \
  --embedding-model "nomic-embed-text"
```

Inspect saved config:

```bash
sqllm config show
```

### 2. Scan schema

```bash
sqllm scan
```

### 3. Enrich missing intents

```bash
sqllm enrich
```

### 4. Explore and edit metadata

```bash
sqllm list
sqllm list --missing
sqllm list --auto
sqllm list --manual
sqllm search user
```

Inside the interactive flow, select a table and choose `Edit metadata`.

### 5. Ask for SQL

```bash
sqllm ask "top 10 customers by total orders this month"
```

## CLI Commands

- `sqllm config set`:
  - writes `~/.sqllm/config.yaml`
  - supports db URL, Ollama URL, and model names
- `sqllm config show`:
  - prints the current saved config
- `sqllm scan`:
  - extracts source DB schema
  - computes schema hash per table
  - updates only changed/new tables in local store
  - removes deleted tables from local store
- `sqllm enrich`:
  - processes tables that have empty intent only
  - asks LLM for `intent` + `conf_score` (JSON format)
  - stores intent and confidence
- `sqllm list`:
  - interactive browser with optional `--missing`, `--auto`, `--manual`
  - supports metadata editing through editor template
- `sqllm search <prefix>`:
  - interactive browser for prefix-based table search
- `sqllm ask "..."`:
  - asks SQL model via tool-calling flow
  - model can call `find_relevant_tables`
  - relevant schema context is retrieved and injected
  - returns final SQL output
- `sqllm export` / `sqllm import`:
  - currently stubs for future work

## Architecture (High-Level)

1. CLI layer (`internal/cli`)

- Cobra commands and user interaction
- Promptui selection and editor-based metadata updates

2. Service layer (`internal/service`)

- `TableService` abstraction for interactive workflows
- Keeps CLI decoupled from direct SQLite store operations

3. Data layer (`internal/db`)

- Source schema extraction (`DBExtractor`) for Postgres/SQLite
- Local store (`SQLiteStore`) for tables/columns/relationships
- Incremental scan logic and table hashing
- Embedding persistence + semantic retrieval

4. LLM layer (`internal/llm`)

- Ollama integration for chat, generation, and embeddings
- Tool-calling support for ask flow
- JSON schema formatting for intent generation

5. Config + logging

- `internal/config`: YAML config load/save
- `pkg/logger`: structured terminal logging

## How Ask Works

`sqllm ask` runs a bounded loop (up to 3 iterations):

1. Send user query + currently retrieved schema context to Ollama chat API
2. If model returns tool calls:
   - validate `find_relevant_tables` arguments
   - retrieve relevant tables from local store
   - add context and iterate again
3. If model returns content without tool calls:
   - treat content as final SQL and print

Table retrieval uses vector similarity with fallback:

- primary: SQL `vec_distance_cosine(...)`
- fallback: in-memory cosine similarity over decoded embedding vectors

## Example Workflows

## Bootstrap from scratch

```bash
sqllm config set --db-url "sqlite:///path/to/app.db"
sqllm scan
sqllm enrich
sqllm ask "show all active users created in the last 30 days"
```

## Improve metadata quality manually

```bash
sqllm list --missing
```

- Select a table
- Choose `Edit metadata`
- Update label, hints, and intent
- Save and exit editor

## Tech Stack

- Language: Go
- CLI: Cobra
- Interactive terminal UI: promptui
- Target DB drivers: `lib/pq` (Postgres), `go-sqlite3` (SQLite)
- Internal cache: SQLite (`~/.sqllm/schema.db`)
- LLM runtime: Ollama HTTP API (`/api/chat`, `/api/generate`, `/api/embed`)
- Config format: YAML (`gopkg.in/yaml.v3`)
- Logging: `log/slog` + `tint`

## Notes and Current Limitations

- Ask loop is capped at 3 iterations.
- Retrieved context is additive inside the loop; there is no context pruning.
- Final SQL is printed directly without SQL parser/validator execution.
- `export` and `import` commands are placeholders.

## Future Improvements

- SQL validation and safe execution preview (`EXPLAIN` / dry-run)
- Context pruning and retrieval ranking improvements
- Better multi-tool orchestration for ask flow
- Implement export/import for schema metadata portability
- Add command-level integration tests for full CLI journeys
