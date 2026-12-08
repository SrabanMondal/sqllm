# Result checks and the schema folder (Haiku 5.5, 60 questions, 2026-12-08)

## Setup

| | |
|---|---|
| Code | `c3f9849` on main (Phase 3 result checks, F.1 compiler, F.2 folder tools) |
| Questions | BIRD Mini-Dev SQLite, the same 60 as every earlier record (`--seed 42`), evidence on |
| Databases | L0 original; L3 padded to ~1,000 tables |
| Model | `claude-haiku-5-5`, default effort, normal API, prompt caching |
| Mode | `agent` with Phase 3 result checks **on** in all four runs; `--folder` off vs on |
| Folder | compiled by `sqllm compile --llm` (F.3): areas from foreign-key components, a page per table, `_joins.md`, `_glossary.md` (LLM meanings), root `README.md` map (~230 tokens at L0, ~1,480 at L3). With `--folder` the map is added to the start context and the agent gets `ls`, `read`, `grep`, `search` on top of its existing tools |
| Duration | 23:25 to 23:57 IST |
| Raw results | `data/2026-12-08-f4-checks-L0.jsonl`, `-checks-folder-L0`, `-checks-L3`, `-checks-folder-L3` |

## Results

| Level | Phase 2 agent (12-07, no checks) | + result checks | + checks + folder | cost / q (checks → +folder) |
|---|---|---|---|---|
| L0 | 73.3% (44/60) | 75.0% (45/60) | 66.7% (40/60) | $0.0017 → $0.0019 |
| L3 | 71.7% (43/60) | 71.7% (43/60) | 78.3% (47/60) | $0.0026 → $0.0030 |

No errored cases. Run cost about $0.55 (ledger $6.512 → $7.064). F.3 LLM compile of 22 stores:
about $0.31 (compiler estimate, entered by hand).

Question by question:

| Comparison | Only the first right | Only the second right |
|---|---|---|
| L0 Phase 2 → checks | 4 | 5 |
| L3 Phase 2 → checks | 3 | 3 |
| L0 checks → checks + folder | 10 | 5 |
| L3 checks → checks + folder | 5 | 9 |

## What actually happened

- **The result checks never fired** (0 of 240 questions). The agent already runs
  `run_query` before submitting and fixes empty results itself; the wrong answers are
  "same row count, wrong values" mismatches that these checks do not target. Accuracy
  changes are noise. Cost unchanged.
- **The folder tools were never called.** With `--folder` the agent was offered 9 tools
  instead of 5 and used none of `ls`, `read`, `grep`, `search` in 120 questions. The only
  thing that changed is the root map in the start context (+~2.9k input tokens / q at L0,
  +~5.8k at L3, mostly cached) and the system prompt paragraph.
- The folder runs moved L0 down 8.3 points and L3 up 6.7 points. Both differences are
  within noise for 60 questions (10 vs 5 and 5 vs 9 discordant; neither significant), and
  they point in opposite directions, so no conclusion about the map either way.

## Conclusions

1. On BIRD, the routed start context already contains the needed tables, so Haiku has
   no reason to explore. The folder "on top" is unused here, as built.
2. The result checks as designed (empty / NULL group / all-NULL column) do not trigger on
   this agent; they would need to target value mismatches to matter, which needs other
   signals.
3. Neither change is worth a 500-question confirmation run yet.

## Next options

- Test the folder where routing cannot hold the answer: Spider 2.0-Lite SQLite tasks,
  or a bigger padded level, or a folder-first mode (start from the map only) to see
  whether the model navigates when it has to.
- Keep `--folder` off by default; keep checks on (no cost, no harm seen).
