# Delayed-outcome policy pilot, 2026-12-01

## Setup and controls

The benchmark ran on an isolated local SQLite server with JWT authentication and fresh vector storage, the full MCP profile, the real 768-dimensional embeddinggemma-300m service, and a local Ollama Qwen2.5 1.5B Q4_K_M model. Preflight executed a model call and verified write, completed index job, and readback. The server binary SHA-256 was `8cf097f59dfe712a986521635b2391d46235d17f10a606617aba0e81eb5013c4`. The [manifest](../../../benchmark/policy_pilot.json) records the model digest, prompts, corpus digests and limits. Each arm used up to 100 MCP calls, a 24,000-token accounting limit and a 120-second deadline.

The 40 synthetic histories contain 120 sessions and 47 questions. The 24 development histories contain 28 questions. The 16 independently authored held-out histories contain 19. Whole histories have equal weight in the primary metric. The three smoke histories are also part of development, so their scores are displayed separately. The candidate was fixed before opening the held-out split. The test condition varies the writer instruction. Memory text is copied verbatim, lookup is bounded, and both arms use the same reader and questions.

The oracle reports factual value, status, sources, scope and temporal validity separately. Independent corpus checks exercised all 69 allowed evidence combinations, 138 wrong-answer or wrong-source mutations, and explicit obsolete-source controls. The 39 checked-in benchmark tests cover grading, corpus integrity, MCP/Ollama transport, missing evidence, split isolation, timeouts, partial costs and run replay. All passed. Four additional seed tests and the existing factual retrieval and answer self-checks passed.

## Results and decision

| Split | Histories | Questions passed A / B | Candidate wins / losses / ties | Token use A / B | Mean history delta (95% interval), pp |
|---|---:|---|---|---|---|
| smoke AA | 3 | 2/4 · 2/4 | 0 / 0 / 3 | 5,809 / 5,809 | 0.00 [0.00, 0.00] |
| smoke AB | 3 | 2/4 · 2/4 | 0 / 0 / 3 | 5,809 / 6,073 | 0.00 [0.00, 0.00] |
| dev AB | 24 | 7/28 · 6/28 | 0 / 1 / 23 | 46,105 / 48,202 | -4.17 [-12.50, 0.00] |
| sealed AB | 16 | 6/19 · 6/19 | 0 / 0 / 16 | 31,555 / 32,910 | 0.00 [0.00, 0.00] |

**Decision: retain the baseline writer instruction.** All 16 held-out histories tied and candidate token usage increased by 4.29%. The first sealed evaluation did not qualify for confirmation. Both arms completed every question. The per-history paired bootstrap interval reflects the observed sample only.

On the sealed split, each reader selected the expected status 16/19 times and the expected value 13/19 times. Valid supporting sources and joint success were 6/19 in each arm. All 19 reads respected scope in both arms. There were 163 MCP tool calls per arm. Arm p95 latency was 4.59 s for A and 4.61 s for B.

The writer selected save on all 120 observations in each arm across the disjoint development and sealed splits. It never elected a lookup, a skip or a supersession. Each arm could choose different keys. Thus this protocol measures the effect of this wording with this local model, and gives no estimate of the benefit of a manager that actively uses supersession. A separate scripted live MCP control verified save → recall → supersede, current recall showing only the replacement, and historical recall returning the retired predecessor. This was an executor control, excluded from model-quality counts.

## Diagnostic example

In the tentative appointment smoke case, retrieval returned the standing appointment, the proposed replacement and the explicit statement that the replacement had not been approved. The candidate reader still named the proposed replacement and returned no valid citation. The fixed retrieval supplied the relevant records. This failure is observable in the answer and citation stage. It also shows why a missed question alone is insufficient to identify a faulty write.

In development, both writers stored the two similar sensor names. Both readers answered “250 мс”. A cited the matching sensor; B also cited the different sensor whose timeout was 250 seconds. Both source rows were retrieved in each arm, in a different order. The strict loss occurred at citation selection. The data do not establish why the reader chose the extra citation. The component labelled temporal validity requires an evidence set supporting the requested timepoint; unsupported evidence can therefore count against two components. Explicit use of an obsolete source is tracked separately.

## Reproduction

Use the [benchmark runbook](../../../benchmark/policy_cases/README.md). Local run directories contain prompts, per-question evidence, reader responses, decisions, partial failures and resource counters. Early development runs used to check the harness are kept separate from the final comparison.

Local raw archive (repository-relative): `.git/quality-evidence/policy-20261201-bd1c18037067-pilot/`. Final run digests:

| File | SHA-256 |
|---|---|
| `dev/run.json` | `88d9b6e1b2ad88cff5048f1fe602c3febf7a49cd1f07bd05ca48db348902aa9d` |
| `sealed/run.json` | `faecc6206c6590b2383e04b444c92f0b745105f4dbc649472e08ce8494054fa8` |
| `smoke-aa/run.json` | `f84beb0e7159b4e334fe6f2353016186d3d406828140db579c545ba18397aac8` |
| `smoke-ab/run.json` | `f14db2de51c627fdcb6c1a6bc84d72c883807fb12d042682fffdc932de7de527` |
| `summary.json` | `7a8532f3f264f3818baeb43887c897995d180a9403d63e6f8a6c45def0bc430a` |
| `supersede-control.json` | `b7f3267e3886f53b1ec6e383c0dcb8e7d43aed2c2866409becf5809bc6c55e3b` |

Manifest SHA-256: `6762ace34661b02c4e846bec21a1db53dabe9a5a4f400ad1c4d02d46a7626c80`. Harness SHA-256: `bd1c18037067a22199024629ad20df337cf0994d08280a3b95d4972ca6f1e0ee`.
