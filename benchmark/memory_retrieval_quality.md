# Measuring project and agent recall in Levara

## Question and acceptance criteria

When a caller asks for a fact, how much of the supporting evidence appears in the first five results from `recall_memory`? Compute Recall@5 separately for each question with gold evidence, then average the fractions. The project document holdout uses the fraction of questions with a matching document **and** answer span. State which profile, corpus and scope density produced each result. A gain of at least 15% relative to a nonzero baseline meets the retrieval target on that workload. For a zero baseline use a 15 percentage point gain. A returned row from a different owner or outside the requested filters invalidates the run.

## Work and Definition of Done

| Task | Definition of Done | Verification |
|---|---|---|
| Establish baseline | Freeze original binary before editing recall. Keep fixture identities, questions, canonical answers, filters and top-k constant across arms. | Compare binary and fixture hashes and check per-arm question coverage. |
| Improve SQL-only recall | A paraphrased question with overlapping terms can find authorized rows when the full phrase is absent. Exact requests and historical lookup keep their semantics. | Go regression tests with SQLite and PostgreSQL, Russian and English, private/shared notes, room, hall, lifecycle, deterministic ties and output cap. |
| Recover candidates discarded by scope filtering | A full global vector page with too few authorized rows triggers one bounded expansion using the same query embedding. | Verify order, output cap, owner isolation, preservation of first-page hits and behavior on a failed second search. Compare regular project queries and deliberately crowded collections. |
| Verify improvement | Measure both binaries on frozen project documentation, agent facts and two public long-term memory datasets. Report missing labels, query errors, scope violations, quality and service profile. | Replay the live MCP tool. Report every prespecified cohort including ties or regressions. |
| Check downstream answers | Use the same frozen reader, prompt and top five retrieved records in both arms. Grade status, value and complete canonical citations. | Run the existing factual answer evaluator on both frozen retrieval outputs and report the full denominator, including unknowns and conflicts. |

## Choice of evaluator

1. **Deterministic evidence matching** is the primary evaluator implemented here. It can identify a missing source, wrong owner, obsolete value or missing part of a multi-source answer without model variability. Public scoring uses dialogue turn IDs on LoCoMo and distinct session IDs on LongMemEval-S.
2. **Frozen reader plus deterministic answer and citation checks** measures what an agent can actually answer from the retrieved context. It costs a model call per question and can reject a correct paraphrase. The repository already has this evaluator in `factual_answer_quality.py`.
3. **Calibrated model judge** is an option for open-ended summaries and paraphrases. Give the judge the question, source passages and anonymized answer, blind the arm and randomize order. Have two human reviewers label a calibration set, report disagreements by error type, and keep source identity, scope and temporal validity as deterministic checks. Add the judge only if exact scoring misses a material set of human-accepted answers.

A new training loop or model fine-tune would be a separate experiment. It would need versioned trajectories, held-out projects, replay of the unmodified manager under the same token budget, and a promotion rule tied to delayed answer utility. The earlier policy experiment and its observed writer/citation failures are documented in the [pilot](../openspec/changes/evaluate-memory-policy-on-delayed-outcomes/evidence.md).

## Relationship to MemRSI

The paper reports 8.6 judge-score points over its strongest controlled baseline averaged across Mem-Gallery, MemEye and LoCoMo. A manager trained on Mem-Gallery gained up to 11.3 points over its untrained manager in seven transfer settings. The authors also evaluated 4B, 9B and 27B managers and different reader models. Those are model- and benchmark-specific outcomes. Here the controlled intervention changes Levara's retrieval code and measures evidence retrieval first, then grounded answers. [MemRSI paper](https://arxiv.org/abs/2611.36706) · [LoCoMo](https://github.com/snap-research/LoCoMo) · [LongMemEval](https://github.com/xiaowu0162/LongMemEval)

## Results on 2026-12-01

| Workload | Baseline | Candidate | What the number measures |
|---|---:|---:|---|
| LoCoMo10, SQL-only | 0.00% | 53.68% | Mean annotated turn Recall@5, 1,982 scored of 1,986 questions |
| LongMemEval-S, SQL-only | 0.10% | 89.52% | Mean annotated session Recall@5, all 500 questions |
| Levara documentation, SQL-only | 0/59 | 43/59 and 44/59 | Top five contained the annotated document and answer span in two independent loads |
| Agent facts, SQL-only | 0.00% | 91.67% | Mean evidence Recall@5 on 36 positive questions |
| Levara documentation, indexed | 51/59 | 51/59 | Same 59 questions with one owner, then with a second owner holding copies of the 190 document windows |
| Agent facts, indexed | 100% | 100% | Mean evidence Recall@5 on 36 positive questions |

Both full public runs used authenticated MCP, 78,299 SQL records, matching corpus contents across arms and zero query errors. On LoCoMo, 1,147 questions improved and 835 tied. Four questions without gold were still submitted and three unresolved reference IDs stayed in the scoring denominator. On LongMemEval-S, 484 questions improved and 16 tied. Questions with adversarial or abstention labels contribute to **retrieval** when their sources are annotated. Public results cover SQLite fallback with text and available captions. The dense-index comparison uses Levara's own cohorts. Full public MRR@5 was 0.000 → 0.441 and 0.002 → 0.893 respectively. The public data preparation pins the authors' originals by revision and SHA-256.

On the ordinary indexed project holdout the second owner reduced the baseline's mean result count to 5.02. Bounded expansion restored it to 10. The number of questions answered by a returned document window at rank ten improved from 51 to 54. This was an exploratory metric. Top-five accuracy stayed at 51 under both owner conditions.

### Indexed project memory with competing owners

This is a stress test of owner filtering. Each owner has a separate private copy of the same 58 notes. The fixed questions and gold answers are unchanged across four densities. Each arm ran 39 questions per condition, with 36 positives for Recall@5. Randomized writes and query-owner rotation do not depend on relevance. Each pair starts from identical persisted SQL and vector bytes. The approximate index rebuild can choose different graph levels on startup.

| Owners sharing a collection | Baseline Recall@5 | Final Recall@5 | Baseline p95 | Final p95 |
|---:|---:|---:|---:|---:|
| 1 | 100.00% | 100.00% | 41 ms | 49 ms |
| 4 | 77.78% | 97.22% | 43 ms | 47 ms |
| 12 | 61.11% | 77.78% | 124 ms | 136 ms |
| 24 | 33.33% | 79.17% | 185 ms | 131 ms |

The final four-condition mean was **68.06% → 88.54%**, a gain of **20.49 percentage points or 30.10% relative**. On a separately seeded earlier run the mean was 67.01% → 92.36%, a 37.82% relative gain. Both runs had zero unauthorized rows or integrity violations. Combined p95 on the final run was 99.2 → 100.4 ms. In the first run, p95 at 24 owners increased from 339 to 513 ms. These two samples do not establish a latency improvement.

### Standard agent memory suite

The final sequential run on disposable authenticated SQLite instances with embeddinggemma-300m covered all 12 categories. On the 19 retrieval queries, Recall@5 was **65.79% → 94.74%**, the fraction of checks passing was **13/19 → 19/19**, and the point-based suite score was **88.9 → 94.4 out of 100**. The suite asks immediately after saving, so its retrieval results include the behavior while the vector index is catching up. The full run's recall latency p95 was 106 → 120 ms.

Four steps failed on the final build: immediate recall after upsert, Unicode round trip, contradiction upsert, and returning pins from wake-up. The last three also failed on the sequential baseline. The first occurred on both binaries in the earlier concurrent runs. Audit timestamps in that run show the candidate recall returned 263 ms before the updated vector finished indexing. Under concurrent test load the broader suite score was 86.1 → 75.0, including two failed isolation fixture writes. That run does not establish a disclosure or a steady-state latency comparison. The sequential test and the dedicated positive-control scope checks are both retained.

### What the agent could answer

A local Qwen2.5 1.5B reader answered all 39 questions in each arm, including three unknowns, with the same temperature, schema, prompt and top-five context budget. Model execution errors were zero. Strict success requires the correct answer status, exact value, complete source keys and exact supporting quotations.

| Mode | Exact answer | Exact answer with correct status and sources | Strict success with full quotations |
|---|---:|---:|---:|
| SQL-only, baseline → candidate | 0 → 15 | 0 → 14 | 0 → 0 |
| Indexed, baseline → candidate | 16 → 16 | 13 → 13 | 0 → 0 |

All 156 observed reader responses had an empty quotes object. In a separate explicit copy control the same model could return a quotation with the existing schema. Source selection was therefore added as a diagnostic after observing the failures. It checks every selected key against the canonical retrieved row, including its owner, content and lifecycle. Regrading the stored responses preserved every original strict grade. The scoring distinction matters for this corpus: the SQL change helped the model answer and select evidence while the reader still failed to transcribe citations.

### Reproduce

Run `python3 benchmark/memory_retrieval_public.py --help` for the pinned corpus import, isolated SQL seed, MCP query and pair comparison. For project documents, `python3 benchmark/memory_retrieval_project.py --help` describes SQL and indexed modes and the second-owner control. The default project fixture reconstructs all 20 real documents from revision `7666a9a8bd6dca829578c5428173aed83b0543dd`. The external WB corpus was unavailable. The project fixture is Levara's own pre-existing holdout.

With two saved server binaries, an embeddinggemma-300m sidecar at the address documented in the runner, and empty output directories, run the indexed stress and answer checks:

```sh
python3 benchmark/memory_owner_density.py --baseline /path/to/baseline --candidate /path/to/candidate --output-dir /tmp/new-density-run
python3 benchmark/factual_answer_quality.py --queries /path/to/factual/queries.json --model qwen2.5:1.5b --url http://127.0.0.1:18434 --output /tmp/new-answers.json
go test ./pkg/mcp ./pkg/bm25 ./pkg/memoryindex ./pkg/memoryhall ./pkg/vsamemory
python3 -m unittest benchmark.test_memory_retrieval_project benchmark.test_memory_retrieval_public
```

Set `LEVARA_TEST_POSTGRES_DSN` to an isolated PostgreSQL instance to execute the PostgreSQL subtests. Strict grader checks run with `python3 benchmark/factual_answer_quality.py --self-check`. The public comparison was repeated on a separately seeded final service. No model was trained in these measurements.

### Remaining work and estimated effort

| Follow-up | Estimate | Definition of Done |
|---|---:|---|
| Measure latency at the production distribution of active records per owner and collection | 1–2 engineer-days, assuming a representative anonymized size distribution is available | Report p50/p95/p99, CPU and rows examined for SQL misses and expensive filtered vector searches on both supported SQL engines. Decide whether an indexed lexical path is needed. |
| Improve answer citations | 1–2 engineer-days for a reader prototype and evaluation | Resolve model-selected evidence IDs against the authorized retrieved rows, preserve the original quoted text, and test conflicts, unknowns, and incorrect or obsolete citations on a second held-out corpus. |
| Calibrate a semantic judge if paraphrases affect decisions | 2–4 engineer-days including two reviewers | Compare blinded model and human verdicts on a pre-labeled holdout, report agreement and disagreement by category, and lock the rubric before using it for promotion. |

These estimates cover the follow-up experiments. A production rollout needs a representative traffic distribution and an accepted latency budget. Training a manager with SFT and GRPO would require its own corpus, compute budget and held-out promotion study.

### Evidence

Local raw results and their SHA-256 manifest are under `.git/quality-evidence/20261201-memory-retrieval/`. The archive contains both public per-question runs, both owner-density snapshots' result IDs, project and factual retrieval rows, frozen reader outputs, the regrading script, the standard suites and Go verification logs. Large public source data can be downloaded from the pinned URLs in the runner.

| Identity | SHA-256 |
|---|---|
| Baseline server | `534bd4481936e83aaf2c8fdd5cb4ce8ee57efe081e1b9c3211e4243e3eb0b99f` |
| First candidate used by the project and reader A/B | `c3187896f46c05e5d23c104dd30a10dadc6d15cd329fbc7ad69a629c979ae250` |
| Final server after preserving first-page hits on second-page SQL errors | `f77f623acd6e003bc6f50775a3558214671a3b80ff4b2ac92ed5a1ebcf63c95f` |
| Final public run, identical to the first verified candidate on every result ID | `52ae208a73936e2581e2e8acedaa2e5a256142e20800225bcfc8b74fc955b6fe` |
| Ollama reader manifest | `f2b0a490f661d58f20c4b98e5797ecf55e6e96293a88b71e96e7cc389f658f7e` |
