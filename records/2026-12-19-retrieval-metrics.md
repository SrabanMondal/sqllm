# Retrieval metrics of the 500-question BIRD runs (computed 2026-12-19, $0)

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
  valid tables), so these metrics describe retrieval, not correctness.
