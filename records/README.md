# Run records

One markdown file per evaluation run: what was run, on which code, with which model and
settings, the results, and what they mean. Raw per-case results (JSONL, one line per
question and mode) are kept in [`data/`](data/) so every number here can be recomputed.

Benchmark: [BIRD Mini-Dev](https://github.com/bird-bench/mini_dev), SQLite version
(CC BY-SA 4.0). Scoring is BIRD's execution accuracy: the set of rows returned by the
predicted SQL must equal the set returned by the gold SQL. "Errored" cases (the LLM
provider failed) are excluded from accuracy and counted separately.

| Date | Record | Model | Questions | Best mode (small schema → ~1,000 tables) | full_schema |
|---|---|---|---|---|---|
| 2026-12-01 | [BIRD-60 baseline](2026-12-01-bird60-nemotron-baseline.md) | nemotron-3-ultra-550b (free router) | 60 | legacy agent 20.0% | 41.7% |
| 2026-12-06 | [Schema scaling, before](2026-12-06-scale-before-haiku.md) | claude-haiku-5-5 | 60 x 4 levels | legacy agent 41.7% → 31.7% | 51.7% → 53.3% |
| 2026-12-07 | [Phase 1: profiles + routed](2026-12-07-phase1-profiles-routed.md) | claude-haiku-5-5 | 60 x 4 levels | routed 68.3% → 61.7% | 63.3% (L0, with profiles) |
| 2026-12-07 | [Phase 2: agent with tools](2026-12-07-phase2-agent.md) | claude-haiku-5-5 | 60 x L0, L3 | **agent 73.3% → 71.7%** | — |
| 2026-12-08 | [Full Mini-Dev: agent on all 500](2026-12-08-full500-agent.md) | claude-haiku-5-5 | 500 x L0, L3 | **agent 72.8% → 76.2%** | — (leaderboard Haiku 5.5: 59.6%) |
| 2026-12-08 | [Result checks and schema folder](2026-12-08-f4-checks-folder.md) | claude-haiku-5-5 | 60 x L0, L3 | checks 75.0% → 71.7%; +folder 66.7% → 78.3% (tools unused; noise) | — |
| 2026-12-09 | [Folder-first: start from the map alone](2026-12-09-f5-folder-first.md) | claude-haiku-5-5 | 60 x L3 | folder-first 68.3% at L3 ($0.0025/q, 4.7 turns, ~1.5k-token start) | — |
| 2026-12-09 | [SQL crash course on failed questions](2026-12-09-f6-sql-guide.md) | claude-haiku-5-5 | 60 L0 failures x 2 arms | rerun 40.7% vs +SQL guide 33.9% (p≈0.45, no gain) | — |
| 2026-12-10 | [Spider 2.0-Lite SQLite tasks: first 10](2026-12-10-spider2-lite-agent.md) | claude-haiku-5-5 | 10 Spider 2.0-Lite local tasks | agent 6/10 ($0.0026/task; databases 4–38 tables) | — |
| 2026-12-10 | [Spider 2.0-Lite, all 135 SQLite tasks](2026-12-10-spider2-lite-full135.md) | claude-haiku-5-5 | 135 Spider 2.0-Lite local tasks | **agent 60.7%** ($0.0023/task; +8.9 pts, p≈0.02) | 51.9% (batch, $0.0008/task) |
| 2026-12-19 | [Retrieval metrics of the BIRD and Spider 2.0-Lite runs](2026-12-19-retrieval-metrics.md) | (computed, $0) | BIRD 500 x L0, L3; Spider 2.0-Lite 135 | BIRD L3: start-context recall 99.0%, final SQL recall 96.0% / precision 97.4%; Spider 2.0-Lite: start-context recall 99.6%, final SQL 87.1% / 94.5% (lower bound) | Spider 2.0-Lite: 87.0% / 95.1% |

## How to add a record

1. Run `sqllm bird-eval ... --out <file>.jsonl` on a committed code version.
2. Copy the JSONL to `records/data/<date>-<name>.jsonl`.
3. Write `records/<date>-<name>.md` with: code commit, command, model and settings,
   results table, failure breakdown, and conclusions. Add a row to the table above.
