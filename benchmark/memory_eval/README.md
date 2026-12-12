# Levara Agent Memory Evaluation

Use this harness to check memory operations, search, session continuity and
isolation through MCP. See [testing](../../docs/testing/README.md) for measured
results and their limitations.

## Run on an isolated target

Prepare a disposable Levara instance with its own SQL database and vector data
directory. Provide the server origin. The harness adds API paths.
Use only synthetic memories. The harness creates users, collections and records.

```bash
export LEVARA_EVAL_URL=http://127.0.0.1:18081
python3 benchmark/memory_eval/run_memory_eval.py \
  --url "$LEVARA_EVAL_URL" --label isolated-local --auth \
  --scale-memories 50 -v
```

For several isolated targets, create a JSON file with one object per target.

```json
[
  {"url": "http://127.0.0.1:18081", "label": "candidate-a", "auth": true},
  {"url": "http://127.0.0.1:18082", "label": "candidate-b", "auth": true}
]
```

Pass it with `--targets /path/to/eval-targets.json`. The repository's
`targets.json` and `run_all_hosts.sh` contain environment-specific host settings.
Do not run them against live data.

Artifacts default to `benchmark/memory_eval/results/`. Use `--output-dir` for a
separate run directory.

- `memory_eval_<label>_<timestamp>.json` — structured report.
- `memory_eval_<label>_<timestamp>.log` — execution log.

The next run with the same label overwrites `memory_eval_<label>_latest.json`.
Keep the timestamped file for comparisons.

## Categories (12 × score 0–3, 36 points maximum)

| # | Layer | Category | What it measures |
|---|---|----------|------------------|
| 1 | L1 | CRUD + memory types | save semantic, episodic and procedural fixtures, recall, upsert and delete |
| 2 | L2 | Retrieval quality | recall@3 and @5, precision@3, NDCG@3, MRR and hit rate across 15 [golden v2](golden_dataset.json) cases and 19 queries, with a separate collection per case |
| 3 | L3 | Latency | save/recall percentiles and 10-way concurrent recall |
| 4 | L4 | Consolidation | dry-run consolidation, pin and wake-up |
| 5 | L0 | Integration | MCP tool surface, diary namespace and agent contract |
| 6 | L5 | Collection isolation | cross-collection recall on the configured cases |
| 7 | — | Edge cases | invalid hall, empty query, Unicode and contradiction upsert |
| 8 | L0 | Observability | doctor, runtime_stats and heartbeat |
| 9 | L6 | Cross-session | reconnect with the same credentials and recall |
| 10 | L5 | Owner isolation | JWT user A versus B in the same collection, requires `--auth` |
| 11 | L7 | Context efficiency | wake_up budget checks |
| 12 | L8 | Scale smoke | recall latency after N saves (`--scale-memories` defaults to 50) |

The overall percentage reflects **category points** out of 36. A perfect
score can still include failed checks. Read per-query metrics, skips, errors
and authentication mode separately.
For example, category 7 earns 3 points when three of its four checks pass.
Category 2 earns 3 points from a query pass rate of at least 95% and mean
recall@3 of at least 85%. Check [coverage limits](#coverage-limits) before
drawing conclusions about a release.

## Preparation and interpretation

- Install dependencies needed by the harness and its imported MCP test client
  in a separate Python environment. Check imports before a timed run.
- Record revision, dirty diff, SQL backend/version, model revision/dimension,
  corpus digest, settings and run command alongside the results.
- Test each SQL backend separately. Configure an embedding service for
  semantic cases and report skips.
- `--auth` registers or signs in test accounts. `LEVARA_TEST_EMAIL` and
  `LEVARA_TEST_PASSWORD` override the main account. Use `LEVARA_TEST_EMAIL_B`
  and `LEVARA_TEST_PASSWORD_B` for the second owner. Keep both accounts on the
  disposable target. Check reports before sharing because authentication
  metadata includes a token prefix.
- Keep normal authentication and rate-limit policy. If the run receives 429,
  report it and schedule a fresh run after the limit window.
- Remove only the disposable instance and its data after preserving the report.

## Related suites

| Area | Location |
|------|----------|
| Go memory tools | `pkg/mcp/tool_save_recall_memory_test.go`, `pkg/mcp/tool_memory_test.go` and related tests |
| HTTP memory and sync | `internal/http/sync_memory_test.go`, `internal/http/mcp_reconcile_memory_test.go` and `internal/api/memories/memory_events_*` |
| End-to-end MCP workflows | `tests/test_mcp_e2e.py` (load, process, search, remember, recall) |
| Palace MCP integration | `tests/test_mcp_palace.py` |
| MCP integration / stress | `tests/test_mcp_integration.py`, `tests/test_mcp_stress.py` |
| Extended harness scenarios | `tests/test_memory_eval_extended.py` |
| Consolidation engine | `pkg/consolidate/*_test.go` |
| Document, identity and sharing acceptance | [document scenario matrix](../../docs/testing/document-workflow-scenarios.md) |
| Search relevance | evaluation tests in `internal/http` |

## Coverage limits

Collection separation (category 6) and authenticated owner isolation
(category 10) test different boundaries. Without `--auth` the default owner
check is skipped and scores zero. Report embedding skips and failed steps
alongside the overall score. Measure statement coverage separately and keep
the revision, command and coverage artifact for that run.

The harness cannot establish any of the following on its own.

- LoCoMo or LongMemEval scores, cross-product comparisons or BM25 versus
  vector recall quality.
- Whether an agent chooses the right facts to save or recall, or answers
  multi-turn questions correctly (layer L9).
- Long-text handling, TTL and decay enforcement, or consolidation apply behavior.
- Sustained throughput or the cost of one million memories (layer L10).
- Crash recovery, backup restore or independent-node synchronization.
- Authorization across all documents, groups, tenants and organizations.
