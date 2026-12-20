# Retrieval metrics of the BIRD and Spider 2.0-Lite runs (computed 2026-12-19 and 2026-12-20, $0)

The BIRD part is below; the [Spider 2.0-Lite part](#spider-20-lite-135-sqlite-tasks) follows it.

Execution accuracy says whether the answer was right. These metrics say whether the agent
found the right tables, so the two kinds of failure can be told apart.

## Setup

| | |
|---|---|
| Runs | [Full Mini-Dev: agent on all 500](2026-12-08-full500-agent.md): `data/2026-12-08-full500-agent-unmasked-L0.jsonl` and `-L3.jsonl` (Claude Haiku 5.5, agent mode) |
| Gold tables | the tables BIRD's gold SQL reads, listed by SQLite's authorizer while the query is prepared against the run's database (L0: the original BIRD databases; L3: the same databases padded to ~1,000 tables) |
| Start context | the tables the routed start context held (`retrieved_tables`; budget 8,000 tokens) |
| Final SQL | the tables the agent's submitted SQL reads, listed the same way |
| How to recompute | `internal/bench/retrieval_report_test.go` (`TestRetrievalReport`; the file says how) |

All 500 gold queries and all 500 predicted queries could be read this way at both levels.

## Results

| | L0 (original) | L3 (~1,000 tables) |
|---|---|---|
| Gold tables per question (average) | 2.33 | 2.33 |
| Tables in the start context (average) | 6.5 | 17.7 |
| **Start-context recall** (share of gold tables present) | 99.8% | **99.0%** |
| Start context held every gold table | 99.4% | 97.6% |
| Start-context precision | 42.9% | 16.2% |
| **Final SQL table recall** | 96.8% | **96.0%** |
| **Final SQL table precision** | 98.3% | **97.4%** |
| Final SQL used every gold table | 92.0% | 90.6% |
| Final SQL used exactly the gold tables | 89.2% | 87.2% |
| Accuracy when the start context held every gold table | 72.6% (361/497) | 76.2% (372/488) |
| Accuracy when it missed one | 3/3 | 9/12 |

At L0 the whole schema usually fits the start context (3 to 13 tables), so the start-context
numbers there mostly show that; L3 is the test of retrieval.

## What it means

- **Retrieval is close to solved on BIRD, even among ~1,000 tables.** The routed start
  context (about 18 tables out of ~1,000) held every needed table in 97.6% of questions, and
  when it missed one the agent found it with its tools in 9 of 12 cases.
- **Most wrong answers are SQL logic, not missing tables.** 23.8% of L3 answers are wrong,
  but the final SQL used every gold table in 90.6% of questions; the failure reviews
  (F.5, Spider 2.0-Lite) found the same: definitions, counting units, ties and near-miss
  numbers.
- **Precision of the final SQL is high (97.4%):** the agent rarely joins tables it does not
  need, including the padding look-alikes.
- Table use does not prove a correct answer (BIRD gold SQL sometimes picks one of several
  valid tables), so these metrics describe retrieval, not correctness. 350 of the 381
  correct L3 answers used every gold table.

## Spider 2.0-Lite (135 SQLite tasks)

| | |
|---|---|
| Run | [Spider 2.0-Lite, all 135 SQLite tasks](2026-12-10-spider2-lite-full135.md): `data/2026-12-10-spider2-lite-full135.jsonl`, both approaches |
| Gold tables | the official list, `methods/gold-tables/spider2-lite-gold-tables.jsonl` in the Spider2 repository (most tasks ship no gold SQL, so the tables cannot be read from it) |
| How to recompute | the same test with `SQLLM_GOLD_TABLES=<that file>` and `SQLLM_MODE=agent` or `full_schema` |

| | agent | full_schema |
|---|---|---|
| Gold tables per task (average) | 2.95 | 2.95 |
| Tables in the start context (average) | 15.6 | whole schema |
| Start-context recall | **99.6%** | 100% (whole schema) |
| Start context held every gold table | 97.8% | 100% |
| Final SQL table recall / precision | 87.1% / 94.5% | 87.0% / 95.1% |
| Final SQL used every gold table | 67.4% | 68.1% |
| Final SQL used exactly the gold tables | 60.0% | 60.0% |
| Correct answers that used every gold table | 56 of 82 | 47 of 70 |

What it means:

- **The start context is not the problem here either:** it held every needed table in
  97.8% of tasks, and these databases are small (4 to 38 tables), so it is close to the
  whole schema.
- **Final-SQL recall against this list is a lower bound.** 26 of the agent's 82 correct
  answers did not use every listed table, so the list includes tables a correct answer can
  do without (other valid join paths, or tables the reference solution used along the way).
  On BIRD, where gold tables come from the gold SQL itself, the same check is 350 of 381.
- **Both approaches pick tables the same way** (87% recall, ~95% precision); the agent's
  +8.9 points of accuracy come from checking values and queries, not from choosing tables.
