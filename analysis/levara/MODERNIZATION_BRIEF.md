# Levara Go core modernization pilot

**Historical record, 2026-10-15 to 2026-10-16.** This brief combines the
assessment, owner decisions, baseline and first extraction. It records
evidence for **Phase 1**. The later phases describe the plan as approved
in October. For current build requirements, consult [go.mod](../../go.mod)
(Go 1.26.12 at consolidation) and the [testing guide](../../docs/testing/README.md).

[Business rules and data objects](BUSINESS_RULES.md) ·
[Architecture](ARCHITECTURE.mmd) · [Interactive topology](TOPOLOGY.html) ·
[Graph data](topology.json) · [Call graph](call-graph.mmd) ·
[Critical path](critical-path.mmd) · [Data lineage](data-lineage.mmd)

## 1. Objective and preflight

The pilot tested whether an HTTP feature could move behind a smaller package
boundary while preserving MCP, REST and gRPC behavior. The owner limited the
work to `cmd/`, `internal/` and `pkg/` on an isolated branch. The repository
contained its build inputs. WebUI, scripts, benchmarks, live data and production
deployments were outside scope. Compatibility mattered to the Mac and Pi
instances, MCP clients, WebUI and the separate 768-dimensional embed service.

On 2026-10-15, the tracked Go inventory covered 982 files, 254,979 lines,
580 test files and 11 binaries. Tracking excluded local virtual environments.
The Gortex graph (99,797 nodes and 396,381 edges) highlighted two places where
a small change could affect many callers.

- `internal/http` spread dispatch, REST, admin, memory and search across 111
  files and 39,992 lines. The reported fan-out for `mcpHandler.Q` was 564.
- `cmd/server/main.go` wired subsystems by hand (fan-out 381, betweenness 133).

The preflight build (`go build ./...`, 32s cold), vet of the three Go trees
and test compilation (`go test -run=NONE ./...`) passed. The
[decomposition ledger](../../docs/product/decomposition-issues-2026-10-05.md)
documented prior SQLite and PostgreSQL checks, a Fiber timeout under load
(I75) and historical metadata migration concerns (I78). Those checks did
not establish atomicity across SQL and vector stores.

### Runtime observations

The Mac instance's Prometheus histogram buckets on 2026-10-15 gave these
estimates. The slow tail of recall warranted checking the external embedding
service. Aggregated buckets alone cannot identify the cause of an individual
slow request.

| Job / tool | Domain | n | p50 | p95 | p99 | p99/p50 |
|---|---|---|---|---|---|---|
| MCP `recall_memory` | Memory recall | 239 | 0.01s | 10s | 10s+ | **≈1000×** |
| MCP `chat_distill` | Chat/AI | 86 | >30s | >30s | >30s | ~1× (uniformly slow) |
| LLM calls | AI/ML | 88 | 30–60s | 60s | 60s+ | ~2× |
| `levara_embed` | AI/ML | 2,236 | ~10s | 10s | 10s | ~1× |
| HTTP api | API | 71 | 0.25s | 5s | >5s | >20× |
| MCP `wake_up`/`save_memory`/`set_context` | Memory | 554 | 0.005–0.05s | ≤0.1s | ≤0.5s | 5–10× |

### Other review findings

The initial scan reported 435 security findings. Review traced the apparent
embedded credentials to synthetic benchmark fixtures. Other hits included the
static WebUI theme script, fixed shell commands, fixture SHA-1 IDs and scanner
state. The later hardening plan lists areas to inspect. These counts describe
the October scan and provide no assurance about subsequent revisions.

The duplication scan found 1,789 pairs in 163 clusters, including generated
stubs. The actionable non-Go examples were 23 similar WebUI hooks and repeated
authentication fixtures in 13 Python test files. The documentation review
flagged HTTP dispatch, the roadmap, dual-host operations, gRPC versioning
and benchmark navigation as gaps.

## 2. Target architecture proposed in October

The design kept a single binary and existing storage and wire contracts.
The package names in this diagram illustrate the planned split.

```mermaid
graph TB
    subgraph Clients
        AG["AI agents (MCP)"]
        WU["webui (Next.js, REST)"]
        CLI["cmd/* CLIs"]
    end
    subgraph LevaraServer["cmd/server (single binary)"]
        WIR["wiring: staged boot modules<br/>(extracted from main.go)"]
        subgraph internalAPI["internal/api — split from internal/http"]
            MCPD["mcpdispatch — MCP tool registry + adapters"]
            PALACE["palace — memory tools surface"]
            RESTAPI["restapi — HTTP/REST handlers"]
            ADMIN["admin — admin routes + gates"]
            STRAT["searchstrategy — registry + policies"]
        end
        GRPC["internal/grpc v1+v2 (unchanged wire)"]
    end
    subgraph Core["domain packages (pkg/* — unchanged imports)"]
        MEM["memory · search · kg · ingest · workspace"]
        AIML["embed(+breaker) · llm(+cache)"]
        ACC["access (RBAC) · audit"]
    end
    subgraph Stores
        WAL[("WAL + collections<br/>internal/store")]
        SQL[("SQLite / PostgreSQL<br/>sqlcompat")]
        NEO[("Neo4j")]
        HNSW[("HNSW vectors")]
    end
    EMB(("embed server :9101<br/>(external, unchanged)"))

    AG --> MCPD; WU --> RESTAPI; CLI --> RESTAPI
    WIR --> internalAPI; WIR --> GRPC; WIR --> Core
    MCPD --> PALACE; MCPD --> STRAT; RESTAPI --> STRAT; RESTAPI --> ADMIN
    PALACE --> MEM; STRAT --> MEM; MEM --> AIML; AIML --> EMB
    Core --> Stores
```

## 3. Phase sequence and pilot evidence

### Phase 1 — Baseline

The pilot branched from `v3` as `refactor/levara-core-1`. Its reference
revision was `89fd6b2493453375d936b71c5e76dad5ff2ad974` on darwin/arm64,
with the Go 1.27.2 toolchain and a Go 1.26.6 module directive. These SHA-256
values apply only to that revision and the pilot comparison.

```
db130ff2be8f37c4adb32bfe8fdc00eea7ddaa1bfba07ef208fc19c75524e1c1  docs/contract.json      (66191 B)
dc5b216cee55c8fc3e1425155687e899a92afb7976a1c70465bde459b4c9c856  docs/contract-core.json (59273 B)
```

The isolated `go test -count=1 ./...` run took 373.44s wall time
(182.06s user, 101.25s system). **61 packages passed, nine had no tests
and one failed.** Under load, `TestLouvain_1K_Performance` reached 94ms
against a 50ms threshold. It passed on its own (0.7s run). The slowest
packages were `internal/http` (315.7s), `internal/store` (56.2s),
`pkg/mcp` (41.5s), `cmd/server` (37.8s), `pkg/access` (32.3s),
`pkg/backup` (32s) and `cmd/cli` (30.6s).

### Reachability review

The graph flagged roughly 35 symbols. **The Go review found zero safe
deletions.** Reference checks needed the actual receiver names, interface
requirements and service registrations. The Python benchmark helper fell
outside the Go review.

| Candidate | What the review found |
|---|---|
| `internal/store/heap.go` | Removing this file broke the build. HNSW uses `searchResult`, `srMinHeap` and `srMaxHeap`. Searching for `MaxHeap` missed the actual name and `container/heap` calls `Push` via an interface. The file was restored. |
| gRPC v1 `ListCollections` and `HasCollection` | RPC clients reach both through the registered service descriptor. [Server bootstrap](../../cmd/server/bootstrap.go) registers v1 and v2. |
| MCP adapters | The `Deps` interfaces in [pkg/mcp](../../pkg/mcp/deps.go) require these methods. `ToolSaveMemory` also called `EmbedAvailable` through the interface. Any interface reduction would require changes to implementations and fakes, followed by contract and test checks. |

The MCP review also covered `CollectionExists`, `CollectionInsert`,
`CollectionInsertDeferredHook`, `CollectionHasRecord`, `OntologyPromptSuffix`,
`PipelineFinalizesStatus`, `RerankEnabled`, `ListLexicalCollections`,
`LogHeartbeat` and `EmbedBatch`. Keep interface requirements distinct from
observed direct calls.

### Pilot extraction

The pilot commits were `8f23fb7`, `64f6e6b` and `92a29fc`. After the
[permission checks](#5-behavior-contract), the team moved the REST memory
handlers and event bus into [internal/api/memories](../../internal/api/memories).
The broader MCP palace work stayed outside this slice.

1. Check imports, tests and references to private handlers before moving a
   slice. `memories_scope_regression_test.go` called private handlers directly.
   Switching to `RegisterMemoryAPI` let it exercise the real wiring.
2. Keep the public registration signature in a thin adapter. The seven
   handlers needed only `Q`, `QArgs`, `RequestContext`, `EgressContext` and
   `DeleteMemory` as function values on `Config`. Only deletion needed a
   closure over `mcpHandler`. Move the bus and its tests with the handlers.
3. Build first, then run focused tests during iteration. At the move boundary,
   run the HTTP suite, compare generated contracts with that move's baseline,
   and run the race detector. Record failures and isolated retries separately.

| Pilot check | Observed result on 2026-10-16 |
|---|---|
| `go build ./...` | Passed on the first attempt after extraction |
| New package | 12/12 passed, including event fan-out, drop, cancellation, SSE format and filter precedence |
| Full `internal/http` suite | Passed in 322.4s |
| Both generated contracts | Byte-identical to the hashes above |
| Race detector | Passed for memories (2.99s) and the HTTP memory/SSE subset (75.5s) |

### Phases 2–5 — Original plan

| Phase | Intended work | Verification or constraint |
|---|---|---|
| 2 | Extract HTTP adapters, search strategy, memory tools, REST/admin and finally MCP dispatch. | Keep compatibility wrappers where callers share dependencies. Compare tool names, argument shapes, errors and route inventory. |
| 3 | Split server initialization into configuration, stores, pipelines and transports using `pkg/runreg`. | Exercise an isolated cold start and compare boot order, logs and flags. |
| 4 | Document gRPC v1 coexistence, review the Go directive, address six random-number and two XML decoder findings, and exclude WebUI dependencies from Go test discovery. | Preserve v1 wire compatibility and test each hygiene change. |
| 5 | Review 143 path joins, four outbound fetch checks and 26 environment defaults flagged by the scan. | Confirm findings individually. The owner retained approval over each patch. |

The approved scope deferred tag unification, the explicit
`supersedes_memory_id` to `superseded_by` correction, WebUI hook and pytest
fixture cleanup, and any production rollout.

## 4. Business walkthroughs

These flows are recorded in the October [topology](topology.json).

| Persona & flow | What happens (business language) | October components | Phase touching it |
|---|---|---|---|
| AI agent: saves and later recalls a memory | Agent stores a durable decision; in a later session it comes back ranked, with history hidden unless asked | `pkg/mcp` tools, `internal/http` dispatch, `pkg/memoryhall`, `internal/store`, `pkg/embed`, `pkg/vectorstore` | 1 (pilot slice and reachability review), 2 (dispatch split) — behavior frozen by RULE-001/015/016/021/022/027 |
| Engineer: ingests a repo, explores knowledge graph | Point Levara at git; it extracts entities/edges with time validity; query who-did-what as-of a date | `pkg/ingest`, `pkg/git`, `pkg/chunker`, `pkg/llm`, `pkg/orchestrator`, `pkg/graphdb`, `pkg/temporal` | None (pkg/* untouched) — RULE-017/018 remain the contract |
| Operator: backs up and restores production | Verified snapshot of collections with isolated restore check | `cmd/backup`, `pkg/backup`, `internal/store`, `pkg/storage` | No structural change — RULE-005/006 |

## 5. Behavior contract

The [business rules](BUSINESS_RULES.md) identify eight P0 behaviors to
preserve. The table maps each to its planned checks. The RULE-023 comparison
had partial source verification and an explicit owner decision.

| Rule | One-line contract | Planned check |
|---|---|---|
| RULE-001 | Hall vocabulary closed; exact match; empty=unset | `pkg/memoryhall` tests (ledger I06) |
| RULE-015 | Same-key save archives retired memory in-transaction | `pkg/mcp/tool_save_recall_memory_test.go` |
| RULE-016 | Superseded hidden by default; includeSuperseded opts in (error asymmetry preserved per B2) | recall tests; check both branches |
| RULE-017 | Exclusive-rel edges auto-close prior open edge (valid_until/superseded_by) | `pkg/orchestrator` upsert tests |
| RULE-018 | Graph upserts deduped, single transaction, dataset-scoped | same |
| RULE-021 | Recall never fails on embed errors — vector→LIKE cascade | embed-degradation tests (breaker suite) |
| RULE-023 | Filters pre-rerank; tags ANY/OR; explicit-filter zero-match = empty; MCP exact vs REST insensitive (dual contract per B4) | integration506 (ledger T10) + contract drift gate |
| RULE-027 | LIKE fallback owner-scoped always | owner-isolation tests (ledger I02/I06 family) |

**B3, API keys can only narrow role access.** The
[policy tests](../../pkg/access/apikey_invariant_test.go) included 15 targeted
cases and a 112-combination conjunction check. The
[adapter tests](../../internal/http/workspace_actor_test.go) checked REST
and MCP. gRPC had no API-key authentication path in the pilot. The access
suite passed in 8.9s and focused HTTP tests passed.

This exposed a correction to RULE-007. At the `RoleAllows` layer,
`normalizeAction` groups delete and share with writes, so an editor passes
those checks. Other authorization gates still apply. The owner had confirmed
an earlier matrix without those permissions. **Q10 remained open** for a
decision about the intended editor permissions.

## 6. Validation strategy

For any future move, establish a fresh baseline on its isolated branch.
Check both SQL backends for storage changes. Compare the generated contracts,
REST routes and gRPC wire surface. Run the full suite and the race detector
before merging. Record the revision, environment, timings, failures and
retries separately from the October figures.

## 7. Owner decisions on 2026-10-16

Alexey Stekov approved the five-phase plan, including documentation of gRPC
v1 retirement without removing any methods, a proposed Go directive increase
to 1.27.2 and a hardening review with separate patch approval. This records
the scope of that approval. The module directive and verification results
for later revisions must be read from those revisions.
