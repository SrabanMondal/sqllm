# BIRD-60 baseline: full_agent vs full_schema (nemotron, 2026-12-01)

## Setup

| | |
|---|---|
| Code | BIRD eval as committed in `632e37e` (the run used the same eval logic before token and cost tracking were added) |
| Benchmark | BIRD Mini-Dev SQLite, 60 questions, stratified by database, `--seed 42` |
| Difficulty mix | 55 challenging, 5 moderate (this release of the question file is 92% challenging) |
| Model | `nemotron-3-ultra-550b` through a free OpenAI-compatible router (served by kilo / NVIDIA) |
| Embeddings | `qwen3-embedding:0.6b` on local Ollama |
| Evidence | On (BIRD's `evidence` hint appended to each question) |
| Table descriptions | Built from BIRD's description CSVs by template, no LLM ("variant A") |
| Pacing | 110 requests/hour (provider limit 120/hour) |
| Duration | 2026-12-01 12:05 to 14:15 IST (2 h 10 min) |
| Raw results | [`data/2026-12-01-bird60-nemotron-baseline.jsonl`](data/2026-12-01-bird60-nemotron-baseline.jsonl) |

Command:

    sqllm bird-eval --questions mini_dev_sqlite.jsonl --db-root dev_databases \
      --sample 60 --seed 42 --max-per-hour 110 --modes full_agent,full_schema

Question ids: 0, 19, 26, 31, 38, 39, 57, 62, 65, 72, 84, 104, 107, 108, 123, 131, 133,
147, 149, 151, 163, 171, 184, 190, 207, 214, 230, 235, 238, 242, 247, 248, 252, 271, 272,
287, 306, 309, 322, 323, 332, 340, 346, 352, 377, 379, 394, 408, 410, 411, 417, 432, 435,
437, 450, 464, 479, 490, 491, 493.

## Results

| Mode | Accuracy | Challenging | Moderate | Errored | Avg LLM calls | Avg time |
|---|---|---|---|---|---|---|
| `full_schema` | **41.7%** (25/60) | 41.8% (23/55) | 2/5 | 0 | 1.0 | 37 s |
| `full_agent` | **20.0%** (12/60) | 18.2% (10/55) | 2/5 | 0 | 2.8 | 93 s |

Average time is dominated by request pacing (one call every ~33 s), not the model.
With 60 questions, each accuracy has a standard error of about 5 to 6 points (a 95%
interval of roughly ±10 to ±13). The modes answered the same questions, and the agent
won only 2 of the 17 questions where they disagreed, so the gap is not sampling noise.

### Per database (correct of n)

| Database | n | full_schema | full_agent |
|---|---|---|---|
| california_schools | 6 | 3 | 0 |
| card_games | 8 | 3 | 0 |
| codebase_community | 4 | 1 | 1 |
| debit_card_specializing | 2 | 0 | 0 |
| european_football_2 | 4 | 2 | 2 |
| financial | 5 | 2 | 1 |
| formula_1 | 7 | 6 | 3 |
| student_club | 4 | 2 | 1 |
| superhero | 6 | 2 | 1 |
| thrombosis_prediction | 10 | 4 | 3 |
| toxicology | 4 | 0 | 0 |

### Overlap between modes

| | Questions |
|---|---|
| Both correct | 10 |
| Only `full_schema` correct | 15 |
| Only `full_agent` correct | 2 |

The agent almost never solves a question that the full-schema prompt misses; it mostly
loses questions the model can solve when it sees every table.

### Why cases failed

| Mode | Cause | Count |
|---|---|---|
| full_agent | SQL ran, wrong rows | 34 |
| full_agent | No SQL within 5 agent turns (ids 108, 131, 230, 248, 271, 322, 394, 410, 437, 464) | 10 |
| full_agent | Valid `WITH ...` query rejected by sqllm's own safety check, a bug (ids 38, 235, 377, 493) | 4 |
| full_schema | SQL ran, wrong rows | 35 |

11 of the 60 agent runs called no tool at all and answered from the initial retrieval.

## Conclusions

1. **On BIRD's small schemas (3 to 13 tables), the agent pipeline loses about half of
   what the same model gets with the full schema.** Same model, questions and evidence,
   so the gap is the pipeline, not the model.
2. **Part of the gap is this run's metadata.** Retrieval embeds table descriptions, and
   variant A's templated descriptions are a poor target for semantic search. Next:
   variant B (sqllm's `enrich`) and C (`enrich` plus BIRD's descriptions).
3. **Two pipeline bugs are measurable:** the `WITH` rejection (4 cases) and giving up after
   5 turns instead of answering from the context gathered (10 cases).
4. **`full_schema` at about 42% on a 92%-challenging set** is a reasonable single-prompt
   level; most of its misses are near-misses under BIRD's strict scoring (for example
   `LIKE '%Flying%'` against an exact keyword match).
