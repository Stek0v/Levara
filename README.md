<p align="center">
  <img src="./assets/readme/hero.svg" width="100%" alt="Levara gives AI agents persistent, structured context through a room-by-hall memory map">
</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26.12-00ADD8?logo=go&logoColor=white" alt="Go version: see go.mod"></a>
  <a href="./docs/api-contract.md"><img src="https://img.shields.io/badge/MCP-native-2658D8" alt="Native Model Context Protocol support"></a>
  <a href="./docs/operations/profile-presets.md"><img src="https://img.shields.io/badge/profiles-personal%20%E2%86%92%20enterprise-17202A" alt="Personal through enterprise runtime profiles"></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-28835E" alt="MIT license"></a>
</p>

<p align="center">
  <a href="./README_RU.md">Русский</a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#capability-map">Capabilities</a> ·
  <a href="#how-it-works">Architecture</a> ·
  <a href="#operations-and-webui">Operations</a> ·
  <a href="./docs/README.md">Docs</a> ·
  <a href="./docs/api-contract.md">API contract</a>
</p>

Levara helps an AI assistant pick up work in a new chat. Ask why the team
changed its return period. The assistant can find the decision in project
memory and check the current rule in the original document. You choose
which sources the assistant may access.

## Why Levara

| I want to | Start here |
|---|---|
| **Understand what the assistant remembers** | [One question and three sources](docs/user/explainer.en.md#one-question-and-three-sources) |
| **Try my connected assistant** | [Two prompts without a terminal](docs/user/explainer.en.md#memory-across-two-chats) · [Find a document](docs/user/explainer.en.md#search-in-the-web-interface) |
| **Connect and configure** | [Local setup](#quick-start) · [Technical quick reference](docs/user/explainer.en.md#technical-quick-reference) |
| **Deploy for an organization** | [Personal through Enterprise](docs/user/explainer.en.md#from-one-person-to-an-organization) · [Test access, RU](docs/testing/document-workflow-scenarios.md) |

[Seven search modes](docs/user/explainer.en.md#seven-search-modes) · [Troubleshooting](docs/user/explainer.en.md#troubleshooting) · [Deployment profiles](docs/operations/profile-presets.md) · [All guides and offline edition](docs/README.md)

## Quick start

Already connected? [Check memory in a new chat](docs/user/explainer.en.md#memory-across-two-chats).
For a local install, use Git, Make and the Go version in [go.mod](go.mod).
These commands assume a fresh SQLite database and port 8080 available.
Skip the clone step if you already have this v3 checkout.

```bash
git clone --branch codex/v3-webui-audit https://github.com/Stek0v/Levara.git && cd Levara
make build
LEVARA_PROFILE=personal LEVARA_MCP_TOOLSET=core DB_PROVIDER=sqlite DB_PATH="$PWD/data/levara.db" \
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 \
  -grpc-port=0 -dim=768 -data-dir="$PWD/data"
```

For a client that accepts MCP configuration in JSON, add this server.

```json
{
  "mcpServers": {
    "levara": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

For other formats, including Codex, see [agent integration](docs/tutorials/02-agent-integration.md).
Refresh the tool list and [check the write and read](docs/user/explainer.en.md#memory-across-two-chats).
SQLite is enough for this exercise. To [check persistence after a restart](docs/tutorials/01-first-memory.md),
reuse the same database file.

For semantic search, set `EMBEDDING_ENDPOINT` and `EMBEDDING_MODEL`,
restart with `-profile=standalone-embed` and match `-dim` to the service output.
The example uses 768 for the [tutorial model](docs/user/getting-started.md#add-semantic-document-search).
Process new documents before searching. PRECISE also needs [MiniLM](deploy/rerank/README.md).

Check what your server advertises:

```bash
curl -fsS http://127.0.0.1:8080/api/v1/admin/mcp/summary | jq '{toolset, advertised_tools}'
# {"toolset":"core","advertised_tools":13}
```

Host-specific configs for Codex, Claude Code, Cursor and Cline live in
[examples/agent-hosts](examples/agent-hosts).

> [!IMPORTANT]
> Personal mode does not require auth by default. Keep the listener on a
> loopback address or enable authentication before exposing it to other machines.

### Docker

Choose loopback port publishing or authenticated network access before starting
Compose. The base compose file publishes host ports on all interfaces and leaves
auth disabled by default. Follow the [Docker recipe](docs/operations/deployment.md#docker)
with explicit settings.

See [docs/operations/profile-presets.md](docs/operations/profile-presets.md) for production-shaped
Personal, Solo Pro, Team, and Enterprise configuration examples.

## Verification and quality

[Local verification](docs/testing/README.md#проверка-режимов-levara) covers MCP discovery,
memory persistence, a two-node sync and protected Team and Enterprise startup.
[Search measurements](docs/testing/README.md#точный-поиск-на-русских-запросах) describe
one archive and include failed attempts as well as latency on successful runs.

## Capability map

The full capability, product-surface and MCP tool-group inventory lives in
[docs/architecture/capability-map.md](docs/architecture/capability-map.md). The generated API inventory
is [docs/api-contract.md](docs/api-contract.md); bootstrap identity endpoints
are described in the [API reader guide](docs/developer/api-reference.md).

## Work with documents and colleagues

Upload a document through WebUI or CLI, check extraction and indexing status,
then verify an answer against its source. Use [document management](docs/user/document-management.md)
for the complete workflow and [acceptance scenarios](docs/testing/document-workflow-scenarios.md)
for partial failures, retries and access checks.

To share one document, open its Access panel or use `levara documents` to grant
a tenant user or group a viewer/editor/admin role. The recipient sees direct
grants under “Documents shared directly with you”; the rest of the dataset stays
closed. For AD, LDAP and SSO deployment choices, start with
[enterprise identity](docs/enterprise/enterprise-identity.md).

## How it works

```mermaid
flowchart TD
  A["Agents over MCP"] --> P["Check action and data access"]
  U["WebUI and CLI over REST"] --> P
  G["Document operations over gRPC v1"] --> P
  P --> M["Memory and tasks"]
  P --> W["Workspace"]
  P --> D["Document processing"]
  P --> S["Search"]
  M --> SQL[("SQLite or PostgreSQL")]
  W --> MD[("Markdown")]
  D --> O[("Originals and extracted text")]
  D --> I["Vector index, BM25, graph"]
  S --> I
  S -.-> R["MiniLM for PRECISE"]
  S -.-> L["LLM for answer generation"]
```

Levara separates authoritative records from derived indexes:

- SQL stores memory, graph metadata, tasks, receipts, identity, and operational
  state.
- Markdown stores human-readable workspace truth.
- HNSW, BM25, and graph projections accelerate retrieval and can be rebuilt.
- Access policy sits above MCP and REST workspace/memory operations.
- Audit and adapter contracts stay outside the core search implementation.

## MCP tool profiles

`LEVARA_MCP_TOOLSET` reduces tool-schema cost by exposing only the surface an
agent needs:

| Tool profile | Intended use |
|---|---|
| `core` | Context selection, wake-up, memory recall/save, search and doctor |
| `memory` | Full memory lifecycle, consolidation, diaries and feedback |
| `workspace` | Core memory plus safe Markdown workspace authoring |
| `ops` | Health, errors, reconciliation, sync, audit and indexing operations |
| `long-horizon` | Scoped memory plus tasks, receipts, validation and completion |
| `full` | Backward-compatible canonical catalogue |

With `LEVARA_PROFILE=personal` and no explicit `LEVARA_MCP_TOOLSET`, the
server advertises `core`; the effective name and source are visible in
`/api/v1/admin/mcp/summary` and the startup log. `light` remains a legacy alias for
`memory`. Tool profiles are not authorization boundaries; JWT/API-key and
workspace policy checks still apply independently.

[Task Runtime](docs/user/long-horizon-runtime.md) uses SQL and requires
`LEVARA_LONG_HORIZON_RUNTIME=1` with `long-horizon` or `full` for MCP.
The WebUI provides read-only inspection. With `full`, `LEVARA_TASK_WORKER=1`
and explicit authority, the built-in worker can read or write Markdown
without indexing. Other actions require an external executor.

## Runtime profiles

Levara uses three different profile controls:

| Control | Values | Purpose |
|---|---|---|
| `LEVARA_PROFILE` | `personal`, `solo_pro`, `team`, `enterprise` | Product and governance posture |
| `-profile` | `standalone`, `standalone-embed`, `full` | Functional server bootstrap |
| `LEVARA_MCP_TOOLSET` | `core`, `memory`, `workspace`, `ops`, `long-horizon`, `full` | MCP schema exposed to agents |

Product profiles share one core engine:

| Product profile | Example deployment | What it adds |
|---|---|---|
| **Personal** | SQLite, local files, local MCP, optional auth | Durable memory and workspace for one developer |
| **Solo Pro** | SQLite or PostgreSQL, sync, backups, optional S3-compatible storage | Several devices or a Mac/Pi setup |
| **Team** | PostgreSQL, required auth, shared workspace, per-agent credentials | Project sharing, ACL, audit and async jobs |
| **Enterprise** | PostgreSQL, tenant enforcement, central identity/audit boundaries | Governance and adapter-based integration |

`LEVARA_PROFILE_STRICT=1` checks required Team/Enterprise configuration before
opening listeners. It does not validate IdP connectivity or the entire deployment.

## Interfaces

| Surface | Default | Current contract | Best for |
|---|---:|---:|---|
| MCP Streamable HTTP (latest) | `/mcp/2026-07-28` | stateless, per-request metadata | Hermes and current MCP clients |
| MCP Streamable HTTP (legacy) | `/mcp` | session-based compatibility | Existing AI agents and IDE integrations |
| REST | `:8080` | [Generated route inventory](docs/api-contract.md) | WebUI, applications and operations |
| gRPC v1/v2 | `:50051` | v1 document upload/cognify/status; privileged raw storage | Scoped v1 document RPCs use JWT and live tenant/document permissions; raw RPCs require active superuser with auth |
| CLI | local binaries | server, client, backup, contract and host tooling | Operators and automation |
| WebUI | `:3000` in development | Next.js application | Users, operators and reviewers |

Configure addresses, SQL and model endpoints using the
[deployment guide](docs/operations/deployment.md).

## Operations and WebUI

The WebUI is a real operating surface over the backend, not a separate data
store:

| Workflow | Screens |
|---|---|
| Knowledge | Datasets, collections, Cognify, search, chat and graph exploration |
| Memory | Memories, memory behavior and scaffold proposals |
| Workspace | Manifest, artifacts, search, authoring, indexing jobs and audit |
| Operations | Dashboard, sync, analytics, administration and settings |

Operational APIs and MCP tools expose:

- dependency health, runtime configuration and collection statistics;
- active/recent ingestion runs, tracked errors and heartbeat history;
- memory SQL↔vector reconciliation and failed index-job retry;
- workspace watch state, conflicts, audit log, indexing and reindexing jobs;
- sync manifests, push/pull status and optional collection transfer;
- Prometheus metrics, JSONL audit export, backup/restore and macOS watchdog
  runbooks.

See [docs/operations/webui-operations.md](docs/operations/webui-operations.md) for setup, monitoring,
security notes, Playwright checks, and operational workflows.

## Security and enterprise boundaries

JWT/API keys, individual dataset grants, workspace access checks, tenant
membership checks, strict startup validation and audit export are available.
`room` and `hall` organize memory; they do not grant or restrict access.

Enterprise identity includes LDAP/LDAPS/StartTLS, browser and bearer OIDC,
SAML SP flows, SCIM Users/Groups and stable SSO identity linking. Document
user/group grants are available through REST, CLI and WebUI. A real AD/IdP
deployment still needs an explicit acceptance test; an Enterprise preset alone
does not establish it.
See [enterprise identity](docs/enterprise/enterprise-identity.md) for supported operations,
route prefixes and lifecycle limits, and [document management](docs/user/document-management.md)
for document grants, group access and revocation.

[Object storage and auditing](docs/enterprise/enterprise-storage-audit.md) support S3,
AWS KMS and queued webhook delivery of MCP and workspace events. Verify key
rotation, restore and delivery with your own services. End-to-end legal hold
remains open. Local storage can still involve remote inference. Check model,
extraction, tracing and sync destinations before processing sensitive data.

## Development

```bash
# Focused every-commit gate
git diff --check
make test-commit

# Profile and public-contract gates
make profile-config-check
make contract-check

# Broader local release gate
make test-release-candidate
```

Useful references:

| Document | Purpose |
|---|---|
| [docs/api-contract.md](docs/api-contract.md) | Generated REST, gRPC, MCP and schema inventory |
| [docs/testing/README.md](docs/testing/README.md) | Results, reproduction commands and coverage limits |
| [docs/operations/profile-presets.md](docs/operations/profile-presets.md) | Runnable product-profile examples |
| [docs/architecture/product-ladder.md](docs/architecture/product-ladder.md) | Capability and enterprise boundary source of truth |
| [docs/product/unimplemented-roadmap.md](docs/product/unimplemented-roadmap.md) | Open acceptance items and decisions, with statuses |
| [docs/operations/webui-operations.md](docs/operations/webui-operations.md) | WebUI setup, monitoring and workflows |
| [docs/user/memory-workflow-skill.md](docs/user/memory-workflow-skill.md) | Install and operate the automatic Levara memory workflow skill |
| [docs/user/long-horizon-runtime.md](docs/user/long-horizon-runtime.md) | Task Runtime setup, lifecycle, evidence and recovery guide |

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md), keep public contract changes explicit,
and run the relevant gates before opening a pull request. Profile claims should
stay aligned with the product ladder; MCP/REST/gRPC changes should regenerate
and validate the canonical contract.

## License

MIT. See [LICENSE](LICENSE).
