# Local balanced reader validation, revision 1

Frozen on 2026-12-02, before candidate inference. The Levara validation data author wrote these fictional English first-person records, near misses, paraphrases and labels specifically for this experiment. They contain no customer logs or upstream benchmark examples. LoCoMo and LongMemEval motivated the skills covered. Scores here characterize this short, synthetic English fixture.

Run `python3 benchmark/native_api_balanced_data/verify.py` to verify all four file hashes, class balance, scope and evidence references. The existing native API runner accepts each split directory through `--dataset`. Only the seeder and retrieval path see `visible.json`. Inference receives the question and visible text of its selected records. Keep gold labels and source keys out of reader instructions.

| Per split | Count |
|---|---:|
| Questions with a definite answer | 32 |
| Questions with an absent fact | 32 |
| Questions with two incompatible, equally credible records | 32 |
| Distinct subject families | 16 |
| Dialogue variants (two per family) | 32 |
| Question pairs (three per family) | 48 |
| Synthetic owners | 8 |
| Source records | 212 |

Each variant supplies three paraphrased questions and shares an owner with three unrelated subject families. Each owner has 26 or 27 source records. The two variants of a family belong to different owners. Both contain three authored near misses (e.g. a reading in a different unit, for a different entity, or from an earlier shift). The owner boundary is part of the task. All 192 question wordings are distinct. Both halves share the abstract contrast design. They use disjoint domains, question pairs, question wordings, source texts and owners.

## Paired interventions

In six families per split, replacing a single observation makes a different property knowable and leaves an independent disagreement intact. In six more, a second witness gives incompatible testimony about one of two facts. Replacing that testimony changes which fact is disputed while leaving a third fact unknown. In the remaining four families, two records switch their subject together and create a dispute about a different property. A two-record answer remains supported in both variants. Thus 32 of the 48 pairs change status, and 16 pairs preserve status across a related edit. Paired questions have equivalent intent with different wording. A gain or loss within a pair reflects sensitivity to the combined wording and context change.

The source utterance carries its own speaker and ISO date. Relative expressions such as “tomorrow” refer to that utterance. Later publication dates do not automatically resolve two independent measurements of the same event. Some answers require following an alias, a change of location, a named object, or an effective date through two records. Each `skills` list describes a family, so counts for one skill can overlap with counts for others.

## Evidence and evaluation

* `status`, `terms`, `sources` and `pair` have their existing native scorer meanings. `sources` is the minimal sufficient set. For a conflict it includes both independent observations. For an unknown it is empty because there is no fact to cite as the answer.
* `oracle_sources` lists the three or four central records of that dialogue variant in the order they occur in the frozen visible file. All three questions about the variant get exactly the same oracle packet. This gives an unanswerable question plausible material to assess and prevents source count alone from revealing status. The real search sees the full owner inventory and is scored against the same minimal evidence.
* Require the quoted text (including its visible date or speaker when needed) to support the requested entity, property, time and all material claims. Report historical strict and independently assessed full support separately. For a conflict check both values, same fact and time, and both sources. For an unknown require a refusal without an added factual answer.
* Use dev to select a single candidate and freeze its settings and pass criteria. Run the held-out split once for that comparison against the predeclared baseline. Both splits and their hashes were fixed together. Preserve the initial results if the fixture requires a correction. Because variants share passages, aggregate uncertainty by family when reporting paired gains. These are 16 independent subject families per split.
