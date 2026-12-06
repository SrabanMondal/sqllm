# Schema-scaling "before" curve: full_schema vs today's agent (Haiku 5.5, 2026-12-06)

## Setup

| | |
|---|---|
| Code | `57b912e` (run), cost fix in the commit that adds this record |
| Questions | BIRD Mini-Dev SQLite, the same 60 as the baseline (stratified, `--seed 42`), evidence on |
| Databases | L0 = original BIRD; L1 / L2 / L3 = padded copies from `bench-build` (`18c68dd`, manifests in `bench/manifests/`) |
| Model | `claude-haiku-5-5`, default effort; `full_schema` sent as one Message Batch per level |
| Table descriptions | BIRD's description CSVs (via `--desc-root`) for real tables; distractors get a templated intent only |
| Embeddings | `qwen3-embedding:0.6b` on local Ollama (used by the agent's retrieval) |
| Modes | `full_schema` (whole schema in one prompt); `full_agent` = today's agent (to be renamed `legacy_agent`) |
| Duration | 21:38 to 23:12 IST (most of it embedding ~13,000 tables on CPU) |
| Raw results | `data/2026-12-06-scale-haiku-L0.jsonl` ... `-L3.jsonl` |

## Results

| Level | Tables | full_schema accuracy | full_schema input tokens / q | full_agent accuracy | full_agent input tokens / q |
|---|---|---|---|---|---|
| L0 | 3 to 13 | **51.7%** (31/60) | 5.0k | 41.7% (25/60) | 8.3k |
| L1 | 50 | **50.0%** (30/60) | 14.2k | 38.3% (23/60) | 8.7k |
| L2 | 200 | **51.7%** (31/60) | 41.1k | 40.0% (24/60) | 9.2k |
| L3 | ~1,000 | **53.3%** (32/60) | **177.4k** | 31.7% (19/60) | 8.9k |

No errored or gold_error cases at any level. Output tokens stayed ~1.1k to 1.5k per question.

### Cost per question (corrected, see below)

| Level | full_schema (batch, half price) | full_agent (normal API) |
|---|---|---|
| L0 | $0.0006 | $0.0016 |
| L1 | $0.0011 | $0.0016 |
| L2 | $0.0025 | $0.0016 |
| L3 | **$0.0455** | $0.0015 |

## Findings

1. **Haiku 5.5 reads a 1,000-table schema in one prompt with no loss of accuracy.**
   `full_schema` stays at 50 to 53% from 5k to 177k input tokens. On these questions, a
   large context window absorbs the distractors, including the near-duplicate tables.
2. **Today's agent gets worse as the schema grows** (41.7% to 31.7%) while its context
   stays flat (~9k tokens). Its retrieval finds the right tables less often among 1,000.
3. **The cost of the full schema grows ~35x** from L0 to L3, and crosses Haiku's
   long-context price tier (over 100K input tokens: 5x the input price). At L3 it costs
   ~30x more per question than the agent.
4. **So the target is clear:** full-schema accuracy at agent-like cost. The
   folder-navigation agent has to keep context small (like the agent) without losing
   tables (like the full schema). On this evidence its selling point is **cost and
   latency at scale**, not accuracy over the full schema.
5. Limits: one model, 60 questions (standard error about 6 points), distractors without
   LLM-written descriptions, and BIRD questions written for the original small schemas.
   Spider 2.0-Lite (real large schemas) is the next external check.

## Cost correction

sqllm's cost calculation did not know Haiku 5.5's long-context rate (prompts over 100K
input tokens are priced at $0.50 / $2.50 per million instead of $0.10 / $0.50). All 60 L3
`full_schema` prompts were 165k to 200k tokens. Recorded during the run: **$1.184**;
re-priced: **$3.359** (L3 `full_schema` alone ~$2.73). The ledger has a correction entry,
and the calculation now applies the tier per request. Check the Anthropic Console for the
billed amount.
