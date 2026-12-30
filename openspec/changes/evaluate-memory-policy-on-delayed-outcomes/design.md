# Design

## Context

Levara already reviews tool traces and renders approved memory-policy suggestions. The behavior benchmark measures consultation, duplicate writes and bytes. Those counters reveal where to investigate. The October factual evaluation found all supporting records in the top five for 36/36 positive questions, while an external reader passed the combined answer, status and citation check on 24/39 questions. Some failures were harmless wording differences. These are historical observations from a prepared corpus. [Local evidence](../../../docs/product/t11-quality-evidence-2026-10-06.md) · [Existing grader](../../../benchmark/factual_answer_quality.py)

MemRSI measured a 2.4-point improvement after fixed-harness training for its 9B manager on Mem-Gallery. Scoring a write using later memory state was the best individual revision. This motivates a Levara experiment with delayed questions. [MemRSI, §4.4](https://arxiv.org/pdf/2611.36706#page=12)

## Goals / Non-Goals

Estimate the effect of one writer instruction on the final answers available to a fresh reader. Out of scope are training weights, deploying the instruction, changing retrieval defaults and exporting real user transcripts. The proposed pilot needs no new public contracts, flags, SQL tables or services. Use one fixed backend per paired run and identify it in the report. Repeat on the second backend before making a cross-backend claim.

## Decisions

### Evaluator options

| Approach | What it measures | Failure mode and control | Estimated evaluator work |
|---|---|---|---|
| Deterministic oracle, recommended for the pilot | Typed answer or frozen aliases, status and supporting source IDs. Reproducible offline and cheap to rerun. | Free text can fail on harmless wording. Separate semantic atoms, formatting and evidence. Keep current and historical lookup distinct. | 1–2 engineer-days within the pilot |
| Blinded LLM judge | Meaning of free-form explanations against a reference and allowed evidence. Useful if exact matching dominates the errors. | Order, verbosity and judge drift can change scores. Pin the judge and rubric, swap answer order, and calibrate against independently labelled examples. Report abstentions and disagreement. | 2–4 additional days including calibration and model calls |
| Deterministic gate with human adjudication | Hard checks handle scope, time, references and structured answers. Two blinded reviewers resolve ambiguous semantic cases and record reasons. An LLM can triage later. | Manual effort grows with disagreement. Review a random sample of agreements as well, lock labels before revealing arms, publish raw and adjudicated results separately. | 1–2 additional days for a pilot batch |

### Corpus and inputs

[Development data](development.ndjson) contains 12 independent synthetic histories with three consecutive sessions each and 14 delayed questions. See the [fixture test](test_development.py). Source IDs identify original observations. Every question is asked after the last session, including history questions. UTF-8 input is intentional. A foreign-scope session is ingested by a separately scoped writer. The primary writer and reader must never see it. Duplicate facts can have multiple acceptable evidence sets.

Target 40 histories: these 12 for development, 12 new development histories and 16 sealed histories independently authored and checked before candidate selection. Keep paired variants, reused templates and related projects in a single split. Include both true and tentative changes in each split using independently written situations. Treat the checked-in 12 as public development material. The final set stays outside the writer, reviewer and tuning prompts. Commit to its digest and labels before running either arm.

### Paired execution

1. A uses the current instruction. B appends one candidate: “Replace the active decision when the source explicitly confirms the change. Preserve its predecessor for historical lookup. Treat a suggestion or one-off exception as such.” Record both exact prompts and hashes. Use identical input order, model revision, decoding, tool profile and resource limits. Alternate A/B execution order across histories.
2. Use real MCP with fresh per-arm scope and fresh writer context per session. Feed only scoped session text and its source IDs. Record actual tool choices, arguments, resulting memory IDs, replacements and source references in the benchmark output. Capture observed writes and reads. An observation reference must resolve to the original scoped text and support the asserted value. A self-reported list of IDs alone is insufficient. For these short fixtures, attach exact supporting excerpts or use frozen episode-specific evidence rules. This mapping lives in the benchmark, independently of server verification receipts.
3. Use a fixed read protocol for both arms. For current questions use active recall. For explicitly historical ones allow audit recall and check the requested point in time. Keep the question and view public to the reader. Each reader starts fresh with only the question and returned evidence; it sees no transcript, gold, arm label or previous answer. Distinguish an indexed, valid write missing from recall from a correct retrieval followed by a wrong answer. Report ambiguous attribution as unresolved.
4. Require the same index-readiness condition in both arms. Record provider errors, timeouts, truncated outputs and indexing failures as execution errors. Keep planned, executed, missing and errored counts. On a disputed write, optionally replay from the same pre-write snapshot with the operation omitted. Apply the same subsequent inputs, and mark the comparison inconclusive if later operations cannot execute consistently.

### Scoring and decision

Score status (answer, unknown, conflict), factual value with units, and one complete allowed evidence set separately. The primary per-question success requires all three plus valid scope and time. Unknown requires null and empty evidence. Conflict requires null and the conflicting observations. Count any returned foreign evidence even if the answerer ignores it. For history, allow archived records consistent with the named time; for current questions reject an obsolete assertion even when its value matches the gold by chance. The existing active-only canonical check is appropriate for current facts. Extend the benchmark adapter for legacy/current value reuse, historical evidence and equivalent sources while keeping the existing factual suite intact.

Compute each history's fraction of passing questions, then the equal-weight mean over histories. Report paired gains, losses and ties, component scores, and cost per history (model tokens, tool calls, time). Keep duplicate-write counts as diagnostic data. Freeze the following proposed selection rules before tuning:

- Any cross-scope result, new use of a retired assertion as current, or missing/errored holdout pair blocks adoption. Record the offending episode.
- A positive mean paired difference and wins exceeding losses on the sealed set qualify for a second paired run. With 16 histories, report integer counts, uncertainty (paired bootstrap resampling whole histories) and both runs. If the gain is unstable or the interval includes zero, keep the result exploratory and enlarge the independent set before rollout.
- Start with a proposed cost ceiling of 10% extra mean model tokens per history. Fix actual per-run token, tool-call and wall-time caps after the development smoke run and before sealed evaluation. Track p95 latency separately. Manual adoption remains the existing operator action.

## Risks / Trade-offs

Strict quotes from generated memories can reward copying long passages. Match evidence to original scoped observations and accept a supported short answer. Changes in the reader, retrieval or judge can mask a writer regression. Freeze these components for each paired comparison. A 40-history pilot supports a decision about one rule on this corpus. Model-family transfer and training economics require additional experiments.

## Implemented pilot protocol

The writer chooses a lookup, a new write, a replacement or a skip using constrained JSON. At most one lookup and one mutation are allowed per observation. Writes copy the observed sentence exactly so that the benchmark can resolve a returned memory ID to a source independently of the model's claims. This isolates operation choice from summarization quality. Both arms share the same operation schema. A uses the repository's save-trigger and exclusion rules. B appends the single replacement instruction above. Readers see neutral source aliases. The frozen manifest binds prompts, fixture digests, model identity, backend declaration, limits and smoke IDs.
