# sqllm

sqllm is a Go command-line tool. You ask a database a question in plain language, and
it answers with a read-only SQL query, which it can also run for you. The long-term aim
is an AI that uses a structured database as its knowledge base. The current scope is
reads only: sqllm never writes to your database.

It works with PostgreSQL and SQLite, and with Claude through Anthropic's API or any
OpenAI-compatible endpoint.

**[Try the live demo](https://sqllm-demo.redwater-75287555.uaenorth.azurecontainerapps.io)**:
ask your own question over a public 999-table database. It runs on free models and shuts
down when nobody is using it, so the first load can take about 10 seconds.

![sqllm demo: a question, the agent's steps, the SQL and the answer](docs/demo.gif)

*The web demo (`sqllm serve`) answering a question over a 999-table database: it starts
from 11 of the 999 tables, checks the real values of one column, tests the query, then
submits it. Shown from a recorded live run on a free model.*

## At a glance

- **Accuracy:** on all 500 BIRD Mini-Dev questions with Claude Haiku 5.5, the agent
  scores **72.8%** on the original databases and **76.2%** when each database is padded
  to about 1,000 tables. The BIRD leaderboard lists Haiku 5.5 at 59.6% (method not
  stated). On the 135 SQLite tasks of Spider 2.0-Lite it scores **60.7%**, against 51.9%
  for sending the whole schema (p ≈ 0.02).
- **Finding the right tables among ~1,000:** the start context (about 18 tables) holds
  every table the answer needs in 97.6% of questions; the final SQL's table recall is
  96.0% at 97.4% precision. Most wrong answers are SQL logic, not missing tables.
- **Cost:** about $0.0025 per question at ~1,000 tables, 18 to 37 times less than sending
  the whole schema, and flat as the schema grows.
- **Deployed on Azure:** the [live demo](https://sqllm-demo.redwater-75287555.uaenorth.azurecontainerapps.io)
  runs on Azure Container Apps with a hosted Postgres database, described in Terraform.
  Every code change is tested, tried in staging and approved before it goes live (see
  [how](#how-the-live-demo-is-deployed)).
- **Measured, not guessed:** every number has a dated record with the commit, command and
  raw per-question results in [`records/`](records/README.md), including the ideas that
  did not help (see [What did not help](#what-did-not-help)).

```mermaid
flowchart LR
  Q[question] --> R[routed start context<br/>embeddings + name match, FK neighbours, 8k tokens]
  R --> A[agent loop]
  A <--> T[search_tables · describe_table · sample_values · run_query]
  A --> S[submit_sql<br/>runs, checks the result]
  S --> O[SQL + rows]
```

## The problem

To write a correct query, a model has to understand the database: which tables exist,
how they join, and how values are written (`'M'` or `'male'`, `2024-01-05` or
`05/01/2024`). Small databases fit in one prompt. Real ones often do not: the schema
(not the data) grows to hundreds or thousands of tables, many of them near-copies
such as archives, staging tables and backups.

Putting the whole schema in the prompt then fills the model's context, costs a lot per
question, and hides the right table among look-alikes. sqllm tries to give the model
only the part of the schema it needs, plus the tools to find the rest, at a small and
flat cost per question.

## Results

Model: Claude Haiku 5.5. Benchmark: BIRD Mini-Dev (SQLite), with BIRD's evidence hints.
Score: BIRD's execution accuracy (the predicted query must return the same set of rows
as the gold query).

L0 is the original BIRD databases (3 to 13 tables each). L3 is the same databases
padded to about 1,000 tables each (see [How the benchmark is built](#how-the-benchmark-is-built)).

### All 500 questions

| Level | sqllm agent | Cost per question | Time per question |
|---|---|---|---|
| L0, original BIRD Mini-Dev | **72.8%** (364/500) | $0.0017 | 5.9 s |
| L3, ~1,000 tables | **76.2%** (381/500) | $0.0025 | 6.8 s |

- **Accuracy holds at ~1,000 tables.** L3 is not lower than L0. The 3.4-point difference
  is within noise (paired test, p ≈ 0.06), so read it as "holds", not "improves".
- **Against the leaderboard:** the [BIRD Mini-Dev leaderboard](https://bird-bench.github.io/)
  lists Claude Haiku 5.5 at 59.6% on SQLite. sqllm's agent reaches 72.8% with the same
  model on the same 500 questions (the current Oct 2026 set). The leaderboard entry does
  not state its method or whether evidence hints were used, so treat the gap as
  indicative. The top entries are Claude Opus 5.5-based systems at about 93%.
- **Cost against sending the whole schema:** on small schemas the agent costs a little
  more (about $0.25–0.55 extra per 500 questions) for about 9 points more accuracy. At
  ~1,000 tables it is 18 to 37 times cheaper than sending the whole schema (batch or
  normal API) and about 23 points more accurate.

Full numbers, per-database results and the cost breakdown are in the
[record](records/2026-12-08-full500-agent.md).

### Does it find the right tables?

Execution accuracy says whether the answer was right. These metrics, computed from the
same 500-question runs at no cost, say whether the agent found the right tables. "Gold
tables" are the tables BIRD's gold query reads (2.33 per question on average).

| | L0 (original) | L3 (~1,000 tables) |
|---|---|---|
| Tables in the start context (average) | 6.5 | 17.7 |
| Start-context recall | 99.8% | **99.0%** |
| Start context held every gold table | 99.4% | 97.6% |
| Final SQL table recall / precision | 96.8% / 98.3% | **96.0% / 97.4%** |
| Final SQL used exactly the gold tables | 89.2% | 87.2% |

When the start context missed a needed table at L3, the agent still answered correctly in
9 of 12 cases by finding it with its tools. So the remaining errors are mostly in the SQL
logic (definitions, counting units, ties, near-miss numbers), which matches the failure
reviews. [Record](records/2026-12-19-retrieval-metrics.md).

### Spider 2.0-Lite: 135 SQLite tasks

[Spider 2.0-Lite](https://github.com/xlang-ai/Spider2/tree/main/spider2-lite) is harder:
long multi-step questions, some with a definition document. Its 135 SQLite tasks run
locally (its BigQuery and Snowflake tasks need cloud accounts) and are scored here with a
Go copy of the official scorer.

| Approach | Accuracy | Cost per task |
|---|---|---|
| **agent** | **60.7%** (82/135) | $0.0023 |
| full_schema (whole schema, one answer, batch) | 51.9% (70/135) | $0.0008 |

The agent was right on 18 tasks the baseline missed, and wrong on 6 it got (p ≈ 0.023).
The official leaderboard reports all 547 Lite tasks together, so this is not comparable to
it. [Record](records/2026-12-10-spider2-lite-full135.md).

These databases have only 4 to 38 tables, and both approaches end up using the same tables
([retrieval numbers](records/2026-12-19-retrieval-metrics.md#spider-20-lite-135-sqlite-tasks)),
so the agent's gain comes from checking values and testing queries before it answers.

### What did not help

Each idea was measured against a control on the same questions; none is on by default.

| Idea | Result | Record |
|---|---|---|
| Result checks after `submit_sql` (empty result, NULL groups) | never fired on the 60-question set; no effect | [F.4](records/2026-12-08-f4-checks-folder.md) |
| Schema folder on top of the agent | tools never called on BIRD; within noise | [F.4](records/2026-12-08-f4-checks-folder.md) |
| Folder-first (start from a ~1.5k-token map) | 68.3% vs 71.7% at L3, within noise, 2 more turns | [F.5](records/2026-12-09-f5-folder-first.md) |
| A short SQL crash course in the system prompt | 20/59 vs 24/59 on failed questions (control: rerun) | [F.6](records/2026-12-09-f6-sql-guide.md) |
| High reasoning effort on failed Spider tasks | same 2/10 as default effort | not recorded (too small) |

Rerunning failed questions with no change at all recovers about 40% of them by chance,
which is why every test of a fix here has a control arm.

### What each part adds (60-question sample)

The same 60 questions (seed 42, stratified by database) for every approach:

| Approach | L0 (3–13 tables) | L3 (~1,000 tables) | Cost per question at L3 |
|---|---|---|---|
| legacy agent | 41.7% | 31.7% | $0.0015 |
| full_schema, no profiles | 51.7% | 53.3% | $0.0455 (177k tokens) |
| full_schema + profiles | 63.3% | not run | |
| routed + profiles | 68.3% | 61.7% | $0.0017 |
| agent | 73.3% | 71.7% | $0.0026 |

What the table shows:

- At 1,000 tables, the agent scores 71.7%, close to its 73.3% on the small schemas.
  Its context stays about the same size at every level.
- Sending the whole schema keeps accuracy at L3 (53.3%), but each question then costs
  about 177k input tokens and $0.0455. The agent costs $0.0026 at L3, about 17 times
  less, and scores 18 points higher.
- Column profiles (real values, ranges, NULL shares) are the largest single gain:
  the same full schema goes from 51.7% to 63.3% at L0 when profiles are added.
- The legacy agent loses 10 points from L0 to L3. Its retrieval finds the right
  tables less often among 1,000.

How sure these numbers are:

- Each variant in this table ran once on 60 questions. The standard error is about ±6
  points, so differences under about 10 points are not reliable on their own. The agent
  rows were confirmed on all 500 questions (above).
- The `full_schema` rows went out as Message Batches (half price). The other rows used
  the normal API.
- The `routed` and `agent` rows used the `samples-unmasked` privacy mode, because BIRD is
  public data. One `routed` run at L0 with the default masked `samples` mode scored
  70.0%.
- `full_schema` with profiles was not run at L3 (it would cost about $2.70 for 60
  questions). The agent was not run at L1 or L2.
- BIRD questions were written for the small original schemas. The padding makes them
  harder to route but does not add new kinds of question.

The dated run records, with the commit, command, settings and raw per-question results
of each run, are in [`records/`](records/README.md):

- [2026-12-06: scaling curve before the changes](records/2026-12-06-scale-before-haiku.md)
- [2026-12-07: column profiles and routed context](records/2026-12-07-phase1-profiles-routed.md)
- [2026-12-07: agent with tools](records/2026-12-07-phase2-agent.md)
- [2026-12-08: agent on all 500 questions](records/2026-12-08-full500-agent.md)
- [2026-12-10: Spider 2.0-Lite, all 135 SQLite tasks](records/2026-12-10-spider2-lite-full135.md)
- [2026-12-19: retrieval metrics of the 500-question runs](records/2026-12-19-retrieval-metrics.md)

## How the benchmark is built

`sqllm bench-build` makes the padded levels from the 11 BIRD Mini-Dev databases:

- L1 = 50, L2 = 200 and L3 = 1,000 tables per database.
- Most added tables are unrelated: whole databases from Spider 1.0 and from the other
  BIRD databases, with their foreign keys kept. A database is never padded with itself.
- The rest are near-duplicates of the database's own tables, holding subsets of its
  rows: `<table>_archive_2019`, `stg_<table>` (one column renamed), `<table>_backup`,
  `<table>_v2` (one column dropped, one renamed) and `<table>_snapshot`. No variant
  holds the first row of its source table, so a query on a variant cannot return the
  right answer by accident. There are at most five variants per table, so
  near-duplicates are 30% of the added tables at L1 and about 3% at L3.
- Each distractor table gets at most 500 rows.
- Every gold query is run again on each padded database and must return the same
  rows as on the original. All gold queries in the committed manifests pass this check.
- The same seed (default 42) gives the same databases.

The manifests in [`bench/manifests/`](bench/manifests/) record every table added to each
database at each level, with its origin and transform. The datasets themselves are
not in the repository (they are CC BY-SA 4.0 and large):

- BIRD Mini-Dev: `sqllm bird-fetch` downloads the questions and the dev databases
  (about 330 MB zipped, 1.4 GB unzipped) into `data/bird`.
- Spider 1.0: download `spider_data.zip` from the Spider site
  (yale-lily.github.io/spider) and unzip it, for example into `data/spider`.

## How it works

Every mode turns a question into one SQL query. After that, all modes share the same
steps: the query is checked with `EXPLAIN`, and if that fails a bounded repair step
asks the model to fix it. With `--run`, the query must be a single `SELECT` (or
`WITH ... SELECT`) with no write or schema keywords, and it runs on a read-only
connection.

**`agent` (the default).** It starts from the `routed` context below and then holds a
short conversation with the model. The model can call read-only tools:
`search_tables` (top 10 tables by meaning and name), `describe_table` (one table in
full, with its profile), `sample_values` (up to 20 distinct real values of a column,
with counts) and `run_query` (one read-only query, first 20 rows, 15-second timeout).
It gives its answer only through `submit_sql`, which runs the query and returns any
error so the model can correct it. Each question has a budget: $0.02, 15 turns and 90
seconds by default. At 80% of any budget the model is told to submit. When a budget
runs out, the agent makes one last request for an answer. With Anthropic, the schema prefix is
prompt-cached, so later turns cost about a tenth of the first.

**`routed`.** If the whole schema fits an 8,000-token budget, it sends the whole
schema. Otherwise it ranks the tables two ways, by embedding similarity to the question
and by question words found in table names, column names and descriptions, and fuses
the two rankings with reciprocal rank fusion (RRF). Each table's foreign-key neighbours
are placed right after it. Tables are then added whole, in rank order, until the
budget is used. It never sends part of a table. One model call, no tools.

**`full_schema`.** Every table in one prompt. This is the baseline.

**Column profiles.** `sqllm scan` reads a sample of at most 20,000 rows per table and
stores, per column: the share of NULL and blank values, the distinct count, the
minimum and maximum, and the most frequent values. `agent`, `routed` and
`full_schema` show these profiles next to the schema (turn off with
`--profiles=false`). They tell the model how values are actually written.

**`legacy_agent`, `legacy_single_shot`, `legacy_no_agent`.** The original
retrieval-first pipeline (up to 5 turns of tool calls over semantic table search, with
at most 4 tables in full and 8 in total). They are kept for comparison. The old names `full_agent`,
`single_shot` and `no_agent` are still accepted.

## Web demo (`sqllm serve`)

`sqllm serve` puts the agent behind a small web page and an HTTP API
(`POST /api/ask`, answered as a stream of events: context, tool calls, SQL, rows). It is
built to be left running in public on free models:

- **Guards:** a daily spend cap kept in a ledger file, a per-IP hourly limit, a
  concurrency limit, a question length cap and a hard deadline per question.
- **Cost per question:** the page shows input, cached and output tokens. For free models, a
  profile's `list_pricing` block adds what the question would cost at the paid list price.
- **Provider chain:** `--profiles a,b,c` (entries may be `name@model`) tries free
  providers in order and fails over fast on rate limits, quotas, timeouts and refusals.
- **Replay:** `--record` saves answered questions; `--replay` serves them with no model,
  database or key ($0), and `--fallback-replay` plays a recorded answer when every live
  provider is busy.

```sh
sqllm serve --replay demo/california_schools-replay.json   # $0, no keys needed
sqllm serve --profile <name>                               # live, one provider
```

`sqllm serve --help` lists every flag.

### How the live demo is deployed

```mermaid
flowchart LR
  P[push to main] --> T[tests]
  T --> B[build image<br/>push to GHCR]
  B --> S[staging, Azure Container Apps<br/>must answer a real question]
  S --> A{approval}
  A --> L[live, Azure Container Apps<br/>same image]
  S --> D[Neon Postgres, read-only<br/>Gemini, OpenRouter, NVIDIA free models]
  L --> D
```

- **Staging first:** after `go vet` and the full test suite, the new image goes to a
  separate staging app and has to answer a real question correctly. Live then waits for a
  manual approval and gets the same image. If a step fails, the live site stays as it is.
- **Infrastructure as code:** [`infra/`](infra) describes both environments in Terraform,
  built from one shared module. The state is in Azure Blob Storage, with locking.
- **No stored cloud password:** GitHub logs in to Azure with a short-lived OIDC token.
  Azure accepts it only from this repository, for the `main` branch or the approved live
  environment, with a role limited to the two resource groups.
- **Secrets stay out of the image:** the API keys and the database URL are Azure secrets,
  passed in as environment variables. The profiles in [`demo/profiles`](demo/profiles)
  hold only the variables' names.
- **Two read-only layers:** the database login can only `SELECT`, with a 15-second
  statement timeout, and sqllm refuses a Postgres connection that is not read-only.
- **Small image:** a [multi-stage build](Dockerfile) puts one static binary and the demo's
  data files on a base image with no shell, run as a non-root user.
- **Rollback:** every image is tagged with its commit, so going back means deploying an
  older tag.

## Experimental: schema folder

`sqllm compile` turns the schema into a folder of markdown an agent can browse like a
code repository: a map (`README.md`, at most 1,500 tokens), one folder per area, one page
per table (columns, profiles, foreign keys, look-alike copies), join paths and a
glossary. Areas follow the foreign-key graph; for schemas with few or no foreign keys, an
optional LLM pass groups tables by topic and folds date-split tables (`ga_sessions_<YYYYMMDD>`)
into one family. Hand-written notes in each file survive recompiles.

It is off by default (`--folder`, `--folder-first`, `--areas` on `bird-eval`), because on
BIRD it did not beat the agent (see [What did not help](#what-did-not-help)): routing
already finds the tables. It is aimed at schemas too large for a routed start context to
cover, such as Spider 2.0-Snow's (up to ~5,000 tables per database); a local table-finding
test for those (`--dataset spider2-snow`, no warehouse needed) is built but not yet run.

## Privacy modes

Profiles and the agent's tools put real values from your database into prompts. The
privacy mode decides how much. Set it with `privacy:` in the profile or with
`sqllm scan --privacy <mode>`. Changing the mode re-profiles every table.

| Mode | What can reach the model |
|---|---|
| `samples` (default) | Counts, ranges and frequent values. Columns that look personal (email, phone, name, address, ID numbers) are masked. |
| `shape` | Counts and numeric or date ranges only. No real text values. |
| `schema` | No profiles. Table and column names and types only. |
| `samples-unmasked` | Like `samples`, with nothing masked. Only for public or benchmark data. |

The agent's tools follow the same mode. In `shape` and `schema` mode, `sample_values`
and `run_query` return counts and shapes instead of real values. A profile stored under
a looser mode is cut down to the current mode before it is shown.

## Quick start

### Build

The SQLite driver is pure Go, so no C compiler is needed. Go 1.26 or later.

```sh
CGO_ENABLED=0 go build -o sqllm ./cmd/sqllm
```

In PowerShell:

```powershell
$env:CGO_ENABLED = '0'; go build -o sqllm.exe ./cmd/sqllm
```

### Keys

API keys are read from environment variables and never stored in a profile. sqllm also
reads a `.env` file from the working directory and then from next to the binary;
variables that are already set win. Copy `.env.example` to `.env` and fill in what you
use. `.env` is git-ignored.

### Profile

Each profile points at one database. Create one interactively with `sqllm init`, or
write `~/.sqllm/profiles/<name>.yaml` yourself and select it with
`sqllm profile use <name>`. Chat and embeddings are configured separately.

If the database URL holds a password, leave `database_url` out and set
`database_url_env: MY_DB_URL`, the variable that holds the URL. `metadata_path` picks the
file for what `scan` stores; by default it is under `~/.sqllm/metadata`, named after the
URL.

Claude through Anthropic's API, with embeddings from a local llama.cpp server that sqllm
starts itself:

```yaml
name: shop
database_url: postgres://reader@localhost:5432/shop?sslmode=disable
provider: anthropic
anthropic:
  api_key_env: ANTHROPIC_API_KEY   # default when empty
  effort: ""                       # "", low, medium, high, xhigh or max
embedding:
  provider: openai                 # any OpenAI-compatible /embeddings endpoint
  base_url: http://127.0.0.1:8081/v1
  api_key_env: ""                  # empty: send no key (local server)
  server:                          # optional: sqllm starts it on first use, stops it at exit
    command: C:\tools\llama.cpp\llama-server.exe
    model: C:\tools\models\qwen3-embedding-0.6b.gguf
    # args: ["--pooling", "last", "-c", "8192"]   # the default
models:
  intent: claude-haiku-5-5
  sql: claude-haiku-5-5
  embedding: qwen3-embedding:0.6b
privacy: samples
```

Any OpenAI-compatible chat endpoint (OpenRouter, a local router, Ollama, llama.cpp,
vLLM) instead of Anthropic:

```yaml
provider: openai
openai:
  base_url: https://openrouter.ai/api/v1
  api_key_env: OPENROUTER_API_KEY  # empty: use SQLLM_API_KEY if set, else no key
```

Gemini, through Google's OpenAI-compatible endpoint, for chat and embeddings. Thought
signatures on tool calls are kept and sent back automatically. Gemini models are not in
sqllm's built-in price table, so add a `pricing` block (USD per million tokens, keyed by
model id) with current prices from https://aistudio.google.com/docs/pricing, or cost
estimates and spend caps count them as $0. `cached_input_per_mtok` is optional and
defaults to the input price. Switching the embedding model means the stored table
embeddings must be made again.

```yaml
provider: openai
openai:
  base_url: https://generativelanguage.googleapis.com/v1beta/openai/
  api_key_env: MY_GEMINI_KEY       # the variable that holds your Gemini API key
embedding:
  provider: openai
  base_url: https://generativelanguage.googleapis.com/v1beta/openai/
  api_key_env: MY_GEMINI_KEY
models:
  intent: gemini-4-hydrogen
  sql: gemini-4-hydrogen
  embedding: gemini-embedding-001
pricing:
  gemini-4-hydrogen:
    input_per_mtok: <USD>          # fill in; the profile is rejected until you do
    output_per_mtok: <USD>
    cached_input_per_mtok: <USD>   # optional
```

For SQLite, use a file path as `database_url`, for example `file:shop.db`.

Local embeddings: download llama.cpp's `llama-server` (the CPU build from its GitHub
releases) and the `qwen3-embedding-0.6b` GGUF model. With `embedding.server` set, sqllm
checks `base_url`'s `/health` before its first embedding: a server already answering is
used as it is; otherwise sqllm starts `llama-server --embedding` with the model, waits
until it is ready, and stops it when sqllm exits (on Windows it also dies if sqllm is
killed). Its output goes to `~/.sqllm/logs/embedding-server.log`. Without `server`, run
any OpenAI-compatible embedding server yourself (Ollama, llama.cpp, vLLM) at `base_url`.

### Use

```sh
sqllm scan                    # read the schema and profile the columns
sqllm enrich                  # one-line description per table
sqllm ask "Which customers placed more than five orders in March?"
sqllm ask --run "Top 10 products by revenue this year"
sqllm ask --mode routed "How many active accounts are there?"
```

`scan` is incremental: it only re-reads tables whose columns or foreign keys changed.
`enrich` calls the intent model once per table that has no description yet; it does not
make embeddings. A table gets one when you edit its description with `sqllm list` or
`sqllm search`. `routed` and `agent` use the embeddings to rank tables when the schema is
larger than the context budget; tables without one are ranked by name, column and
description matches only.

`ask` prints the SQL. With `--run`, it also runs the query and prints up to 100 rows.

Other commands: `sqllm profile list | current | use <name> | update <name>`,
`sqllm list [--missing | --auto | --manual]` and `sqllm search <prefix>` to view and
edit table descriptions (opens `$EDITOR`).

## Reproducing the evaluation

These runs call a paid model. `bird-eval` stops before the total spend recorded in its
ledger (`spend-ledger.jsonl` next to `--out`, or `--ledger`) passes `--budget-usd`
(default $5).

1. Get the data (see [How the benchmark is built](#how-the-benchmark-is-built)):

   ```sh
   sqllm bird-fetch --dir data/bird
   ```

2. Build the padded levels into `data/bench/L1`, `L2` and `L3`:

   ```sh
   sqllm bench-build --bird-questions data/bird/mini_dev_sqlite.jsonl \
     --bird-db-root data/bird/dev_databases --spider-dir data/spider/spider_data
   ```

   Flags: `--levels` (default `L1:50,L2:200,L3:1000`), `--seed` (42), `--max-rows`
   (500), `--near-share` (0.3), `--out-dir` (`data/bench`), `--manifest-dir`
   (`bench/manifests`), `--dbs` (only some databases).

3. Run the evaluation with a profile whose `sql` model is the one you want to test.
   On the original databases:

   ```sh
   sqllm bird-eval --questions data/bird/mini_dev_sqlite.jsonl \
     --db-root data/bird/dev_databases \
     --modes agent,routed --privacy samples-unmasked --out results-L0.jsonl
   ```

   On a padded level, point `--db-root` at the level and `--desc-root` at the
   original databases, which hold BIRD's column descriptions:

   ```sh
   sqllm bird-eval --questions data/bird/mini_dev_sqlite.jsonl \
     --db-root data/bench/L3 --desc-root data/bird/dev_databases \
     --modes agent --privacy samples-unmasked --out results-L3.jsonl
   ```

Defaults match the records: `--sample 60`, `--seed 42`, `--evidence`, `--profiles`,
`--context-budget 8000`. Agent budgets: `--agent-budget-usd 0.02`,
`--agent-max-turns 15`, `--agent-timeout 90s`. With the Anthropic provider,
`full_schema` questions go out as one Message Batch (`--batch`, on by default).

Results are appended per question, so an interrupted run resumes where it stopped
(`--redo` runs cases again). Provider failures are counted as `errored`, not as wrong
answers. The first run on a level embeds every table with the embedding model and
caches the result in `--work-dir`; at L3 that is about 11,000 tables.

## Legacy synthetic benchmark

`sqllm eval` runs the three `legacy_*` modes on a small generated e-commerce database.
The question sets are `eval/dataset.json` (4 questions, the default) and
`eval/full.json` (40 questions; `--dataset eval/full.json`). Its questions name the exact tables, columns and
values, so it mostly measures SQL transcription, not text-to-SQL. It is kept for
history only; use `bird-eval` for real measurements.

## Project layout

- `cmd/sqllm`: entry point; loads `.env`.
- `internal/cli`: commands, the ask pipeline and its modes (`ask_routed.go`,
  `ask_agent.go`, `ask_agent_tools.go`), `bird-eval` and `bench-build`.
- `internal/llm`: Anthropic and OpenAI-compatible clients, tool calls, prompt caching,
  Message Batches, retries, token and cost metering.
- `internal/db`: schema extraction and the local SQLite metadata store (tables,
  embeddings, column profiles, privacy modes).
- `internal/profile`: column profiling and personal-data detection.
- `internal/bench`: BIRD, Spider 1.0, Spider 2.0-Lite and Spider 2.0-Snow loaders,
  `bird-fetch`, the padded-level builder, BIRD row-set scoring and the Spider 2.0 scorer.
- `internal/folder`: the schema folder compiler (experimental).
- `internal/server`: `sqllm serve`, its guards, provider chain and replay.
- `internal/config`, `internal/runtime`: profiles, `.env` loading, and profile-to-runtime
  resolution.
- `internal/service`: table operations for `list` and `search`.
- `internal/graph`: schema graph utilities (not used by the ask pipeline).
- `bench/manifests`: what `bench-build` added to each database at each level.
- `infra`: Terraform for the demo: a shared module, `live` and `staging`.
- `records`: dated evaluation records and raw results.

`export` and `import` are stubs.

## License

MIT. See [LICENSE](LICENSE).
