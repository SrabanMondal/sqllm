# Folder-first: the agent starts from the folder map alone (Haiku 5.5, L3, 2026-12-09)

## Setup

| | |
|---|---|
| Code | `e8f642b` on main (`--folder-first`) |
| Questions | BIRD Mini-Dev SQLite, the same 60 as every earlier record (`--seed 42`), evidence on |
| Database | L3: original BIRD databases padded to ~1,000 tables |
| Model | `claude-haiku-5-5`, default effort, normal API, prompt caching; Phase 3 result checks on |
| Mode | `agent --folder-first`: the first message holds only the folder map (`README.md`, ~1,480 tokens) and the question. No routed tables, no question embedding. Its own system prompt: map → area page → table pages; `search`/`grep` when the map does not point to an area; prefer originals over "Similar tables" copies. All tools available (`ls`, `read`, `grep`, `search`, `search_tables`, `describe_table`, `sample_values`, `run_query`, `submit_sql`) |
| Folder | the LLM-enriched folders from F.3 |
| Raw results | `data/2026-12-09-f5-folderfirst-L3.jsonl` |

## Results (L3, 60 questions)

| Approach | Accuracy | Cost / q | Turns avg (p90, max) | Time / q | Input tokens / q |
|---|---|---|---|---|---|
| agent + checks (routed start, 2026-12-08) | 71.7% (43) | $0.0026 | 2.35 (4, 5) | 7.8 s | 33.6k |
| agent + checks + folder on top (2026-12-08) | 78.3% (47) | $0.0030 | 2.28 (3, 4) | 8.3 s | 39.4k |
| **folder-first** | **68.3% (41)** | **$0.0025** | 4.70 (6, 10) | 10.4 s | 42.5k |

No errored cases. Run cost $0.148 (ledger $7.064 → $7.212).

Question by question: routed + checks only 7 vs folder-first only 5; folder on top only 9 vs
folder-first only 3. Neither difference is significant at 60 questions.

## How it navigated

Tool calls over 60 questions: `run_query` 59, `read` 51, `describe_table` 47, `sample_values`
24, `search_tables` 17, `grep` 15, `search` 8, `ls` 3. It mixed the folder tools with the
table tools it already knew: `read` for area pages, `describe_table` for table details.

No predicted query used an archive, backup, staging, snapshot or `_v2` copy (the routed
agent used one once on these 60). The "Similar tables" note on each page appears to steer
it to the original tables.

## What it means

- **Haiku can navigate a 1,000-table schema from a ~1.5k-token map.** It finds the right
  tables with about 2 extra turns, at the same cost per question as routing (the start
  context is much smaller, so the extra turns cost about the same as the routed 8k slice
  saved).
- **The start context no longer grows with the schema**: ~1.5k tokens for the map at 1,000
  tables, vs the routed slice that fills its 8k budget. That is the property that should
  matter on schemas too big for a routed slice to hold the answer.
- **On BIRD it is not more accurate.** 68.3% vs 71.7% routed is within noise; the
  map-on-top setup scored highest (78.3%) but also within noise of both. BIRD questions
  need 2–4 tables that routing already finds.
- **It is slower**: 10.4 s vs 7.8 s per question, from the extra turns.

## Next

Spider 2.0-Lite (SQLite tasks): real large schemas where a routed slice is more likely to
miss what the question needs. Compare routed agent, map on top, and folder-first there.
