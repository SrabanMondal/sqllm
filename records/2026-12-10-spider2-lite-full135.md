# Spider 2.0-Lite, all 135 SQLite tasks: agent vs full schema (Haiku 5.5, 2026-12-10)

## Setup

| | |
|---|---|
| Code | `253b150` on main |
| Benchmark | [Spider 2.0-Lite](https://github.com/xlang-ai/Spider2/tree/main/spider2-lite), all 135 `local` tasks (SQLite, 30 databases of 4–38 tables). External-knowledge documents passed as evidence |
| Scoring | the official Spider 2.0-Lite rules, reproduced in Go (see [the first 10-task record](2026-12-10-spider2-lite-agent.md) for the rules and the scorer check) |
| Model | `claude-haiku-5-5`, default effort; privacy `samples-unmasked` |
| Approaches | **agent**: the default agent (routed start context, tools, result checks), normal API with prompt caching. **full_schema**: the whole schema with column profiles in one prompt, one answer, sent as one Message Batch (half price), with a repair call when the SQL fails to run |
| Command | `sqllm bird-eval --profile haiku --dataset spider2-lite --spider2-root <Spider2>/spider2-lite --db-root <localdb> --sample 0 --modes full_schema,agent --privacy samples-unmasked --query-timeout 120s --budget-usd 9.00` (the 10 agent tasks of the first record were resumed, not rerun) |
| Raw results | `data/2026-12-10-spider2-lite-full135.jsonl` (`question_id` is the number of the instance id) |

## Results (135 tasks)

| Approach | Accuracy | Cost / task | Total | Turns avg | Start context | SQL that failed to run |
|---|---|---|---|---|---|---|
| **agent** | **60.7% (82)** | $0.0023 | $0.315 | 2.19 | ~3.9k tokens | 0 |
| full_schema (batch) | 51.9% (70) | $0.0008 | $0.102 | 1.00 | ~3.9k tokens | 6 |

Question by question: both correct 64, agent only 18, full_schema only 6, neither 47.
Sign test on 18 vs 6: p ≈ 0.023. **The agent is better here, not by chance.**

full_schema on the normal API would cost about twice the batch price (~$0.0016 per task);
the agent costs about 1.4× that for +8.9 points.

Run cost $0.392 (ledger $7.490 → $7.882; the user raised the stop to $9.00 for this run).
The most expensive agent task cost $0.0115, under the $0.02 per-question cap.

## By database (agent / full_schema correct)

bank_sales_trading 8/9 of 15, IPL 7/8 of 11, city_legislation 9/7 of 10, f1 3/2 of 9,
Brazilian_E_Commerce 3/3 of 8, oracle_sql 4/4 of 8, modern_data 6/6 of 7, sqlite-sakila
6/5 of 7, complex_oracle 5/2 of 6, education_business 3/3 of 5, Db-IMDB 3/2 of 5,
EU_soccer 4/3 of 5, log 1/2 of 5; the other 17 databases hold 1–3 tasks each.

## What it means

- **On hard questions over small schemas, the agent's tools pay off.** The schema is the
  same size in both arms (~3.9k tokens), so the gain comes from running queries, checking
  values and fixing SQL before submitting, not from schema routing. full_schema submitted 6
  queries that did not run even after repair; the agent none.
- **The gain is the same order as on BIRD at L3**, at a similar cost per task ($0.0023 vs
  $0.0025 on BIRD L3).
- **No comparison with the official leaderboard.** It reports scores over all 547 Lite tasks
  (BigQuery, Snowflake and SQLite together) and lists no Claude Haiku 5.5 entry; the SQLite
  tasks are generally the easier part. This record is a within-project comparison.
- Folder engineering was not tested: with 4–38 tables per database there is nothing to
  navigate.
