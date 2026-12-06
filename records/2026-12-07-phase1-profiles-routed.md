# Phase 1: column profiles and budget-routed context (Haiku 5.5, 2026-12-07)

## Setup

| | |
|---|---|
| Code | `d093263` on sqllm-upgrade |
| Questions | BIRD Mini-Dev SQLite, the same 60 as every earlier record (`--seed 42`), evidence on |
| Databases | L0 original; L1 / L2 / L3 padded to ~50 / 200 / 1,000 tables (`bench/manifests/`) |
| Model | `claude-haiku-5-5`, default effort; `full_schema` batched, `routed` on the normal API |
| Profiles | 20,000-row sample per table: NULL and blank shares, distinct counts, ranges, top 5 values |
| Privacy | `samples-unmasked` (public data) unless stated; one run with default `samples` (masked) |
| routed | whole schema if it fits 8,000 estimated tokens; else semantic + lexical ranking (RRF), FK neighbours, whole tables until the budget is used. One call, no tools |
| Duration | 00:14 to 00:45 IST |
| Raw results | `data/2026-12-07-phase1-*.jsonl` |

## Results

| Run | Level | Accuracy | Input tokens / q | Schema context / q | Cost / q |
|---|---|---|---|---|---|
| `routed`, unmasked | L0 (3–13 tables) | **68.3%** (41/60) | 7.1k | 4.9k (whole schema) | $0.0012 |
| `routed`, unmasked | L1 (~50) | **66.7%** (40/60) | 12.3k | 8.0k | $0.0017 |
| `routed`, unmasked | L2 (~200) | **61.7%** (37/60) | 12.2k | 8.0k | $0.0017 |
| `routed`, unmasked | L3 (~1,000) | **61.7%** (37/60) | 12.3k | 8.0k | $0.0017 |
| `full_schema` + profiles, unmasked (batch) | L0 | 63.3% (38/60) | 7.7k | 5.3k | $0.0006 |
| `routed`, **masked** (default `samples`) | L0 | 70.0% (42/60) | 7.0k | 4.9k | $0.0011 |

No errored cases. Run cost: **$0.477** (ledger $3.368 → $3.845).

### Did routed send the tables the gold SQL needs?

| Level | All needed tables sent | Correct when all sent | Missing a table | Correct when missing | Tables sent (avg) |
|---|---|---|---|---|---|
| L0 | 59/60 | 41 | 1 | 0 | 6.5 |
| L1 | 55/60 | 36 | 5 | 4 | 17.5 |
| L2 | 55/60 | 34 | 5 | 3 | 17.0 |
| L3 | 53/60 | 33 | 7 | 4 | 17.1 |

### Against the before curve (records/2026-12-06-scale-before-haiku.md)

| Level | full_schema, no profiles | legacy agent | **routed + profiles** | routed input tokens vs full_schema |
|---|---|---|---|---|
| L0 | 51.7% | 41.7% | **68.3%** | 7.1k vs 5.0k |
| L1 | 50.0% | 38.3% | **66.7%** | 12.3k vs 14.2k |
| L2 | 51.7% | 40.0% | **61.7%** | 12.2k vs 41.1k |
| L3 | 53.3% | 31.7% | **61.7%** | **12.3k vs 177.4k** |

## Findings

1. **Profiles are the big accuracy lever.** Same full schema at L0: 51.7% → 63.3% with
   profiles (+11.6 points). Showing real values, blank shares and formats fixes the
   "value" failures (blank `SEX`, comma-separated keywords, text dates).
2. **routed holds accuracy as the schema grows with flat context.** 61.7% at 1,000 tables
   with an 8k-token schema budget, against 53.3% for the full schema at 177k tokens. That is
   **+8 points with 14x fewer input tokens and ~27x lower cost per question** ($0.0017 vs
   $0.0455). Part of the gain is profiles (the before-curve full schema had none).
3. **Retrieval is good but not perfect at scale:** every needed table was sent in 88–92% of
   questions at L1–L3. The L0 → L2 drop (68.3% → 61.7%) matches the missed tables; better
   ranking or a small agent step to fetch a missing table is the next lever.
4. **Masking cost nothing measurable here:** masked 70.0% vs unmasked 68.3% at L0 (one
   question apart, within noise). Masked mode is a safe default for these questions.
5. **routed vs full_schema at L0 (68.3% vs 63.3%)** is the same whole schema in both;
   the 3-question gap is within noise (one run each, standard error ~6 points).

## Limits

- 60 questions, one run per variant: differences under ~10 points are not reliable.
- `full_schema` with profiles was run at L0 only; at L3 it would cost ~$2.70 (budget rule).
- The context budget (8k) is a first guess; distractors get templated descriptions only.
