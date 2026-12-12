# Levara Capability Map

_Last verified: 2026-12-12._ See the [runtime diagrams](../user/operating-modes.ru.md),
[generated inventory](../api-contract.md) and [deployment profiles](../operations/profile-presets.md).

The Personal preset advertises `core` on `/mcp` by default. Each operation
also depends on its data sources, feature flags and the caller's permissions.

## Capabilities by area

| Area | Implemented capabilities |
|---|---|
| **Agent memory** | `save_memory`, filtered recall, wake-up briefings, pins, room × hall routing, per-agent diaries, chat recall, deletion, consolidation and revert, provenance-preserving supersession |
| **Search and knowledge** | WAL-backed HNSW, BM25, hybrid RRF, rerank routing, RAG and graph search, temporal validity, path queries, communities, structured filters, Git-aware analysis |
| **Ingestion** | Add/list/prune data, Cognify and Codify pipelines, status tracking, deduplication, embeddings, graph extraction, drift checks |
| **Verifiable workspace** | Markdown context and artifacts, search/read/write/commit/revert/delete, manifests, conflicts, access checks, audit log, watch mode, indexing and reindexing jobs, retries, reconciliation and GC |
| **Long-Horizon Task Runtime** | Scoped tasks, Definition of Done, versioned plans, dependent steps, atomic leases, immutable receipts, checkpoints, blockers, crash recovery, risk-based reviewer policy, deterministic completion and verified-memory promotion |
| **Operations** | Doctor checks, runtime and ingestion snapshots, recent errors, heartbeat, memory-index health/retry, SQL↔vector reconciliation, workspace job/watch health, Prometheus metrics |
| **Sync and storage** | Mac/Pi and peer sync, scoped manifests and status, backup/restore tooling, SQLite or PostgreSQL metadata, local or S3-compatible raw-object storage |
| **Identity and governance** | JWT and API keys, dataset sharing, per-document user/group grants, workspace and tenant checks, LDAP/AD, browser and bearer OIDC, SAML SP, SCIM Users/Groups, S3, AWS KMS and queued audit delivery |
| **Product surfaces** | MCP Streamable HTTP, REST, gRPC v1/v2, CLI tools, Next.js WebUI, feedback and memory-behavior analytics |

## MCP tool groups

| Group | Tools | Responsibility |
|---|---:|---|
| Workspace | 25 | Context, artifacts, authoring, revisions, indexing, jobs and audit |
| Memory | 14 | Lifecycle, recall, consolidation, supersession and wake-up |
| Operations | 9 | Health, errors, reconciliation, indexing and runtime state |
| Task | 8 | Long-Horizon Task Runtime (flag `LEVARA_LONG_HORIZON_RUNTIME`) |
| Data | 5 | Add, list, drift, delete and prune |
| Search | 4 | Hybrid/graph search, entities and communities |
| Cognify | 3 | Cognify, Codify and run status |
| Chat | 4 | Save, recall, search and distill chat records |
| Git | 3 | Commit analysis, Git search and graph pruning |
| Context | 2 | Project context selection and retrieval |
| Diary | 2 | Per-agent isolated notes |
| Feedback | 2 | Retrieval feedback and statistics |
| Sync | 2 | Cross-instance synchronization and status |

Group counts describe the canonical catalogue, not what a given deployment
advertises: toolset profiles (`core`, `memory`, `workspace`, `ops`,
`long-horizon`, `full`) and feature flags narrow the live `tools/list`. Check
`tools/list` on your connection or `/api/v1/admin/mcp/summary` on the server.

## Runtime notes

- [Task Runtime](../user/long-horizon-runtime.md) requires SQL and `LEVARA_LONG_HORIZON_RUNTIME=1`.
  Use `long-horizon` or `full` for the ledger. The optional built-in worker needs
  `full`, `LEVARA_TASK_WORKER=1` and authority for specific workspace reads or
  writes without indexing.
- [Memory Commit](../developer/memory-commit.md) adds preview and apply to `memory` and `full`
  with `LEVARA_MEMORY_COMMIT=1`. These two tools are outside the base inventory.
- SQL recall and an existing BM25 index can work without an embedding service.
  Dense retrieval needs compatible embeddings. [PRECISE](../user/search-strategies-guide.md)
  also requires MiniLM for nonempty candidate lists.
- [Notebook routes and the WebUI page were removed](../operations/notebook-sunset.md).
