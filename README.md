# sqllm Implementation Spec

This document details the exact control flow, data movement, and fallback routines for the `sqllm` CLI.

## 1. Storage & Configuration

### Application Configuration
Loaded from `~/.sqllm/config.yaml`. Defines:
* `database_url`: Connection string to target DB (Postgres/SQLite).
* `ollama_base_url`: HTTP endpoint for the local LLM.
* `models`: Strings mapped to `intent`, `sql`, and `embedding`.

### Internal Schema Store
Operations read/write to an internal SQLite database at `~/.sqllm/schema.db`. 
* **`tables`**: `id`, `name`, `intent`, `intent_source` (manual/auto), `intent_confidence`, `embedding` (BLOB of JSON float array).
* **`columns`**: parent `table_id`, schema attributes (`type`, `not_null`, `is_foreign_key`, `ref_table`, `semantic_hint`).
* **`relationships`**: Maps `from_table` to `to_table` tracking explicitly defined foreign keys.

## 2. Command Control Flow

### `sqllm scan`
1. Connects to the target database configured in `database_url` via `database/sql`.
2. Selects all base tables, iteratively fetches column definitions and explicit foreign-key constraints.
3. Opens `~/.sqllm/schema.db`.
4. Executes `DELETE FROM tables`, `DELETE FROM columns`, `DELETE FROM relationships`.
5. Inserts the newly extracted schema structures sequentially. LLM attributes (`intent`, `embedding`) map to `NULL`.

### `sqllm enrich`
1. Executes `SELECT * FROM tables` and loads columns/relationships from `schema.db`.
2. Constructs an in-memory directed graph object.
3. Inserts nodes (tables) and directional edges (foreign keys).
4. Executes `TopologicalSort()` to yield an ordered array of tables prioritizing independent tables first (handles cycles by dropping back-edges).
5. Begins sequential processing loop for each table:
   * **Intent Generation**:
     * If `intent_source == "manual"`, bypasses generation.
     * Else, concatenates `Table Name`, `Columns (Name, Type, PK, FK refs)`, and parent table intents into a string.
     * Executes `POST /api/generate` to Ollama (`stream=false`, `system=IntentSystemPrompt`, `model=cfg.Models.Intent`).
     * Executes `UPDATE tables SET intent=?, intent_source='auto', intent_confidence=0.6`.
   * **Embedding Generation**:
     * Passes the final `intent` string to `POST /api/embeddings` (`model=cfg.Models.Embedding`).
     * Receives `[]float32` vector response.
     * Executes `json.Marshal(vector)` into a byte array and runs `UPDATE tables SET embedding=?`.

### Interactive Inspection Commands
**`sqllm list [--missing|--auto|--manual|--search <query>]`**:
1. Connects to `schema.db` and executes `SELECT` natively filtered by boolean flags matching `intent_source`.
2. Invokes `promptui.Select` to render an interactive runtime terminal scroll-list bound to the returned struct array.

**`sqllm show <tableName>`**:
1. Queries `schema.db` executing `GetTableByName(tableName)`.
2. Emits strictly formatted `stdout` merging the loaded DB `intent` string, `intent_confidence`, `intent_source`, and explicitly unmarshalled `ColumnData` constraints and relationships.

**`sqllm edit <tableName>`**:
1. Queries `schema.db` executing `GetTableByName(tableName)`.
2. Blocks terminal UI allocating `go-editor`, invoking the user's host environment `$EDITOR` (e.g. `vim`, `nano`) pointed at a dynamic `os.TempDir/sqllm-*.txt` cache pre-filled with the current `intent`.
3. Monitors execution sequence actively halting execution pipeline until editor thread termination.
4. Reads mutated text contents natively.
5. Executes `UPDATE tables SET intent=?, intent_source='manual', intent_confidence=1.0 WHERE name=?`.
6. Enforces that the manual user intentionally runs `sqllm enrich` again independently to recompute the dense arrays bridging mathematical geometries against explicitly typed logic overrides.

### `sqllm ask "<query>"`
1. Instantiates `OllamaClient` targeting `cfg.Models.SQL` with `system=AskSystemPrompt`.
2. Initializes an empty `retrievedTables` map.
3. Begins Reasoning Loop (max `i < 3`):
   * Constructs string: `<query>` + Iterates through `retrievedTables` appending `"-- Table <name>: <intent>\n"`.
   * Executes `POST /api/generate` with the consolidated prompt.
   * Strings.TrimSpace response.
   * **IF** response prefix matches `"SEARCH "`:
     * Extracts table names located before `" FROM SCHEMA"`.
     * Passes the extracted string to `FindRelevantTables()`.
     * Maps the returned `TableSchema` structs into `retrievedTables`.
     * Executes `continue` (loop + 1).
   * **ELSE**:
     * Assumes response is SQL syntax.
     * Prints string to `stdout`.
     * `return nil` (exit program).
4. If loop exits `i == 3`, throws explicit max-iteration error.

## 3. Vector Similarity Fallback (`FindRelevantTables`)
When `ask` triggers a search:
1. Passes the raw extracted `"SEARCH"` string to `POST /api/embeddings` to generate `queryEmb ([]float32)`.
2. Attempts native Database execution:
   * `SELECT ... ORDER BY vec_distance_cosine(embedding, ?) LIMIT 2`. 
3. **Fallback Logic**:
   * If the SQLite execution errors (typically indicating `sqlite-vec` CGo libraries are not dynamically loaded in the binary compilation), it catches the error.
   * Loads `SELECT * FROM tables` natively into Go memory.
   * Iterates sequentially over every table comparing `cosineSimilarity(queryEmb, table.Embedding)` using explicit `math.Sqrt` dot evaluations.
   * Pushes float scores to a Go slice, executes `sort.Slice` descending, and returns top `K=2` structures natively back to the Ask loop.

## 4. Specific Implementation Limitations
* **Iteration Boundary Hard Cap**: The `ask` loop enforces a rigid 3 evaluation limit. If query construction requires retrieving more than 3 distinct semantic pivot structures, the query aborts unconditionally.
* **Accumulational Context Bloat**: The loop appends newly retrieved schemas into the active context builder sequentially. Retrieved context is never pruned nor evicted, explicitly forcing proportional text ballooning upon each consecutive iteration. 
* **VSS Parsing Constraints**: `FindRelevantTables` explicitly relies on `json.Marshal` logic mapped directly into DB `BLOB` columns for standard SQLite compatibility, rather than native multi-dimensional bytes formats. This forces massive Go unmarshalling penalties dynamically degrading execution times natively on the in-memory fallback routines when table iterations expand severely.
* **Output Validation Passthrough**: The LLM `Generate()` response string is routed explicitly to `stdout` with absolutely zero AST syntax parser validation execution or EXPLAIN constraint-checking bounding against the target external database.
