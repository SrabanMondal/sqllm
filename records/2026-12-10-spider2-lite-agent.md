# Spider 2.0-Lite, SQLite tasks: first 10 with the agent (Haiku 5.5, 2026-12-10)

## Setup

| | |
|---|---|
| Code | `e662d1d` plus the Spider 2.0-Lite adapter and scorer (`internal/bench/spider2.go`, `spider2_score.go`, `--dataset spider2-lite`), committed with this record |
| Benchmark | [Spider 2.0-Lite](https://github.com/xlang-ai/Spider2/tree/main/spider2-lite), the 135 `local` tasks (SQLite). Databases from the official `local_sqlite.zip` (30 databases, 4–38 tables each) |
| Questions | 10, a seeded stratified sample (`--sample 10 --seed 42`, one per database): local030, local041, local062, local098, local156, local169, local193, local258, local273, local336. External-knowledge documents passed as evidence (local258, local336) |
| Scoring | the official Spider 2.0-Lite rules, reproduced in Go: every gold column (or the `condition_cols` ones) must equal some predicted column after the pandas CSV round trip; NULL counts as 0; numbers within 0.01; row order ignored (all 135 tasks set `ignore_order`); several gold files, any one may match |
| Model | `claude-haiku-5-5`, default effort, normal API, prompt caching; agent mode with result checks (default), privacy `samples-unmasked` |
| Command | `sqllm bird-eval --profile haiku --dataset spider2-lite --spider2-root <Spider2>/spider2-lite --db-root <localdb> --sample 10 --seed 42 --modes agent --privacy samples-unmasked --query-timeout 120s --budget-usd 7.67` |
| Raw results | `data/2026-12-10-spider2-lite-agent.jsonl` (`question_id` is the number of the instance id: 30 = local030) |

Scorer check ($0): of the 24 tasks that ship gold SQL, 16 score 1 against their own gold
results. The other 8 are data problems (the gold SQL fails or returns other columns or values
than the gold CSVs; listed in `spider2_score_test.go`). An empty result scores 0 on all 24.
The official Python scorer was not run side by side (no Python on this machine).

## Results

| Approach | Correct | Cost / task | Total | Turns avg (max) | Time / task |
|---|---|---|---|---|---|
| agent | **6 / 10** | $0.0026 | $0.026 | 2.3 (7) | 14.3 s |

95% interval for 6/10 is roughly 31%–83%: ten tasks show the order of magnitude only.

Ledger $7.464 → $7.490.

## The four misses

All four used the right tables; each is a hard multi-step calculation.

- **local258** (IPL, bowling figures from a definition document): 330 rows against gold
  variants of 329 or 330 rows; the economy rate, strike rate or best-figures values differ.
- **local156** (bank_sales_trading, yearly Bitcoin price by region): the averages differ
  from every gold variant (gold about 8,031 or 8,051 for India 2018) and the first year
  per region was handled differently.
- **local336** (f1, overtakes by category in the first five laps, with a 2,200-character
  definition document): 4 rows, as gold, but other counts. The most expensive task: 7
  turns, $0.0086.
- **local273** (oracle_sql, FIFO picking): a different result from the gold's two rows.

## What it means

- **The adapter and scorer work end to end**, and a task costs about the same as a BIRD
  question at L3 ($0.0026), far below the $0.008–0.015 estimate.
- **These SQLite tasks test hard questions, not schema size.** The 30 databases have 4–38
  tables, so the whole schema fits the agent's start context; the folder is not expected to
  help here. The large schemas of Spider 2.0 are in its BigQuery and Snowflake tasks.
- No comparison with published Spider 2.0-Lite scores: those cover all 547 tasks (mostly
  BigQuery and Snowflake), and 10 tasks are too few.
