# Phase 2: multi-turn agent with tools (Haiku 5.5, 2026-12-07)

## Setup

| | |
|---|---|
| Code | `a98b25e` on sqllm-upgrade |
| Questions | BIRD Mini-Dev SQLite, the same 60 as every earlier record (`--seed 42`), evidence on |
| Databases | L0 original (3–13 tables); L3 padded to ~1,000 tables |
| Model | `claude-haiku-5-5`, default effort, adaptive thinking (thinking blocks kept and sent back unchanged) |
| Mode | `agent`: starts from the `routed` context (8k budget, profiles, `samples-unmasked`), then a multi-turn conversation with prompt caching and tools `search_tables`, `describe_table`, `sample_values`, `run_query`, `submit_sql` |
| Budgets | $0.02, 90 s and 15 turns per question; nudge at 80%; always ends with an answer |
| Duration | 01:08 to 01:23 IST |
| Raw results | `data/2026-12-07-phase2-agent-unmasked-L0.jsonl`, `-L3.jsonl` |

## Results

| Level | Tables | full_schema, no profiles (12-06) | routed + profiles (Phase 1) | **agent (Phase 2)** | agent cost / q |
|---|---|---|---|---|---|
| L0 | 3–13 | 51.7% | 68.3% | **73.3%** (44/60) | $0.0017 |
| L3 | ~1,000 | 53.3% ($0.0455 / q, 177k tokens) | 61.7% | **71.7%** (43/60) | $0.0026 |

No errored cases, no warnings in the logs. Run cost: **$0.258** (ledger $3.845 → $4.103).

### Against routed, question by question

| Level | Both correct | Only agent | Only routed | Net |
|---|---|---|---|---|
| L0 | 35 | 9 | 6 | +3 |
| L3 | 31 | 12 | 6 | +6 |

### How the agent worked

| | L0 | L3 |
|---|---|---|
| Average turns | 2.0 | 2.3 |
| Average input tokens / q (all turns, mostly cache reads) | 17.7k | 33.0k |
| Average output tokens / q | 1.0k | 1.1k |
| Questions using `run_query` | 43 | 50 |
| Questions using `sample_values` | 16 | 15 |
| Questions using `search_tables` / `describe_table` | 1 / 2 | 6 / 6 |
| Questions still missing a needed table at the end | 0 | 2 (routed alone: 7) |

Prompt caching worked as designed: the first turn writes the ~10k-token prefix, later
turns read it (e.g. `cache_write_tokens=10008`, then `cache_read_tokens=10008`), so extra
turns cost about a tenth of the first.

## Findings

1. **The agent removes most of the scale penalty.** At 1,000 tables it scores 71.7%, close
   to its 73.3% on the original small schemas, against 61.7% for routed and 53.3% for the
   full schema. Missing tables at L3 fell from 7 questions to 2: the agent searches for and
   describes a table when the routed context lacks one (6 questions at L3, 1 at L0).
2. **It checks its work.** Most questions use `run_query` before submitting (43/60 at L0,
   50/60 at L3) and a quarter look at real values with `sample_values`.
3. **Cost stays tiny and flat.** $0.0026 per question at 1,000 tables, ~17x cheaper than the
   full schema while 18 points more accurate. Caching keeps extra turns cheap.
4. **Compared with routed the gain is real but modest per question**: net +3 at L0 and +6 at
   L3. With 60 questions and one run each, the L0 difference is within noise; the L3 gain
   (12 only-agent vs 6 only-routed) points the right way but is not conclusive on its own.

## Limits

- One run per mode on 60 questions; standard error ~6 points.
- L1 and L2 were not run for the agent (budget); the curve between is assumed, not measured.
- Result checks beyond SQL errors (empty results, NULL groups) are Phase 3, not in this run.
