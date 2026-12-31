# Levara

**Local project memory for AI agents.** Pick up where you left off, even in a different IDE.

> **New chat** · Why does Atlas run reports on a replica?<br>
> **Agent** · To keep reporting queries off the primary database.

Save the decision once. Any authorized MCP client connected to the same Levara
server can retrieve it, along with the reason behind it.

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26.6-00ADD8?logo=go&logoColor=white" alt="Go version: see go.mod"></a>
  <a href="./docs/api-contract.md"><img src="https://img.shields.io/badge/MCP-native-2658D8" alt="Native Model Context Protocol support"></a>
  <a href="./docs/profile-presets.md"><img src="https://img.shields.io/badge/profiles-personal%20%E2%86%92%20enterprise-17202A" alt="Personal through enterprise runtime profiles"></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-28835E" alt="MIT license"></a>
</p>

[Русский](README_RU.md) · [Quick start](#quick-start) · [Two-chat demo](#try-it-in-two-chats) · [Project folders](#keep-memory-with-your-project) · [Architecture](#how-it-works) · [Profiles](#runtime-profiles) · [Docs](docs/README.md)

## Quick start

[Download Levara for Apple Silicon or Linux ARM64](https://github.com/Stek0v/Levara/releases/latest). Extract the archive, run `set -a && source profiles/personal.local.env.example && set +a`, then use the server command below. To build from source, follow all four commands.

Start the Personal HTTP server with Bash, Git, Make and Go 1.26.6 or later.
SQLite is built in. The demo works without PostgreSQL or an embedding model.

```bash
git clone --branch main https://github.com/Stek0v/Levara.git && cd Levara
make build
set -a && source deploy/profiles/personal.local.env.example && set +a
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 -grpc-port=0
```

Connect your [MCP client](examples/agent-hosts) to `http://127.0.0.1:8080/mcp`.
The server listens only on this computer. Enable authentication before
allowing network access.

<details>
<summary>Example MCP client configuration</summary>

```json
{
  "mcpServers": {
    "levara": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

</details>

### Try it in two chats

**Chat 1 · Save a decision**

Ask your agent to run these two tools.

> Select collection `atlas` with `set_context`. Use `save_memory` with key
> `report-source`, room `database` and hall `decision`. Save the following decision.
> “Run reports on the read replica to reduce load on the primary database.”

**Chat 2 · Recover the reason**

Start a fresh chat in the same client or another one connected to Levara.

> Select `atlas` with `set_context`. Use `recall_memory` to look for `reports`
> in room `database`, hall `decision`. Where should Atlas run reports and why?

The agent can now answer from the stored decision. Try `wake_up` for a short
project briefing, or change the room to focus on another subsystem.

### Check the connection

In another terminal, use curl and jq to check the active MCP tool profile.

```bash
curl -fsS http://127.0.0.1:8080/api/v1/admin/mcp/summary | jq '{toolset, advertised_tools}'
# {"toolset":"core","advertised_tools":13}
```

The Personal preset uses `core` on the session-based `/mcp` endpoint.
The stateless `/mcp/2026-07-28` endpoint omits `set_context`. Supply the
collection with every request there.

### Add semantic search

Run a compatible embedding service, then restart Levara with
`-profile=standalone-embed`, `-embed-endpoint` and `-embed-model`. Match the
model and vector dimension of existing indexes. In `standalone`, an explicit
`-embed-endpoint` is required to enable embeddings. For `cognify` over MCP,
choose a toolset that includes it, such as `full`.
[Compare search strategies](docs/search-strategies-guide.md).

### Keep memory with your project

On macOS and Linux, use the **Personal project registry** to keep each
project’s memory and indexes in its own `.levara` directory. This is a
separate launch mode from the HTTP quick start.

1. Run `./levara-server personal serve` to start the local registry.
2. Configure your MCP client to launch `/path/to/levara-server personal mcp -project /absolute/path/to/project` over stdio. Use absolute paths to the binary and a trusted project in your IDE.
3. Connect to create or open the project. Named collections load on demand.
   When the last client disconnects, the project process exits.

For hybrid recall, serve E5 at the example endpoint and start the registry
with this command in step 1.

```bash
LEVARA_PERSONAL_REFINE=incremental ./levara-server personal serve \
  -embed-endpoint=http://127.0.0.1:9101/v1/embeddings \
  -embed-model=multilingual-e5-base-q8_0-roles
```

For local keyword search without a model, omit both embedding flags.
BM25 finds matching terms, E5 finds related ideas, and `room` × `hall` narrows the search to a
subsystem and record type. The BM25 index stays on disk while its reader
cache is released on idle.

[Set up or move a project](docs/product/project-server-c.ru.md) · [E5 and BM25 benchmarks](docs/product/project-personal-bm25.ru.md) (Russian)

### Docker

Choose loopback port publishing or authenticated network access before starting
Compose. The base compose file publishes host ports on all interfaces and leaves
auth disabled by default. Follow the [Docker recipe](docs/deployment.md#docker)
with explicit settings.

See [docs/profile-presets.md](docs/profile-presets.md) for production-shaped
Personal, Solo Pro, Team, and Enterprise configuration examples.

## Why Levara

- **Project memory.** Choose a collection per project, a room for the
  subsystem and a hall for the kind of record. Use `wake_up` for a short
  briefing and `recall_memory` for a focused lookup.
- **Traceable decisions.** Supersede an old decision while retaining its
  history. Keep human-readable project notes in the Markdown workspace.
- **One server, four profiles.** Start locally, sync across devices or
  configure shared access for a team. The Go server also provides hybrid
  search, a temporal knowledge graph and Task Runtime. The optional WebUI
  runs as a separate Next.js service.

For backups, include the workspace files, WAL and indexes alongside SQL.

## Verification and quality

[Reproduce the test run](docs/testing.md) from 2026-09-05 covering SQLite
and PostgreSQL regressions, parsers for seven document formats and 42
Chromium WebUI tests with mocked APIs. The guide lists the revision, commands
and separate integration checks for owner isolation, sync and OCR.

[CI checks](.github/workflows/go-ci.yml) · [Personal search measurements](docs/product/project-personal-bm25.ru.md)

## Capability map

Explore [capabilities and MCP tools](docs/capability-map.md), browse the
[generated API contract](docs/api-contract.md) or start with the
[API reader guide](docs/api-reference.md) for identity setup.

## Work with documents and colleagues

Upload a document through WebUI or CLI, check extraction and indexing status,
then verify an answer against its source. Use [document management](docs/document-management.md)
for the complete workflow and [acceptance scenarios](docs/document-workflow-scenarios.md)
for partial failures, retries and access checks.

To share one document, open its Access panel or use `levara documents` to grant
a tenant user or group a viewer/editor/admin role. The recipient sees direct
grants under “Documents shared directly with you”. The grant applies only
to that document. For AD, LDAP and SSO deployment choices, start with
[enterprise identity](docs/enterprise-identity.md).

## How it works

```mermaid
flowchart LR
  Agents[AI agents and IDEs] --> MCP[MCP tool profile]
  WebUI[WebUI and applications] --> REST[REST API]
  SDKs[SDKs and services] --> GRPC[gRPC v1/v2]

  MCP --> Policy[Access and tenant policy]
  REST --> Policy
  GRPC -->|v1 document RPCs| Policy
  GRPC -->|Raw storage RPCs| Admin[Active superuser in auth mode]
  Admin --> Search[Search engine]

  Policy --> Memory[Durable memory]
  Policy --> Workspace[Markdown workspace]
  Policy --> Tasks[Task Runtime]
  Policy --> Search

  Memory --> SQL[(SQLite / PostgreSQL)]
  Workspace --> Markdown[(Markdown files)]
  Workspace --> Jobs[Index and audit jobs]
  Tasks --> SQL

  Search --> HNSW[HNSW + WAL]
  Search --> BM25[BM25]
  Search --> Graph[Temporal graph]
```

Levara keeps the original records and builds search indexes from them.

- SQL stores memory, graph metadata, tasks, receipts, identity, and operational
  state.
- Markdown files hold the workspace notes you can read and edit.
- HNSW, BM25, and graph projections accelerate retrieval and can be rebuilt.
- Access policy sits above MCP and REST workspace/memory operations.
- Audit and adapter contracts stay outside the core search implementation.

## MCP tool profiles

Use `LEVARA_MCP_TOOLSET` to keep tool descriptions short and show each
agent only the tools it needs.

| Tool profile | Intended use |
|---|---|
| `core` | Context selection, wake-up, memory recall/save, search and doctor |
| `memory` | Full memory lifecycle, consolidation, diaries and feedback |
| `workspace` | Core memory plus safe Markdown workspace authoring |
| `ops` | Health, errors, reconciliation, sync, audit and indexing operations |
| `long-horizon` | Scoped memory plus tasks, receipts, validation and completion |
| `full` | Backward-compatible canonical catalogue |

With `LEVARA_PROFILE=personal` and no explicit `LEVARA_MCP_TOOLSET`, the
server advertises `core`. Check `/api/v1/admin/mcp/summary` or the startup log
for the effective profile and its source. `light` is a legacy alias for
`memory`. JWT, API keys and workspace policies still govern access independently.

Task Runtime requires SQL, `LEVARA_LONG_HORIZON_RUNTIME=1` and the
`long-horizon` or `full` toolset. The WebUI shows steps and evidence in
read-only mode. To let the built-in worker run authorized `workspace_read`
and `workspace_write` actions, set `LEVARA_TASK_WORKER=1` and explicitly select
`LEVARA_MCP_TOOLSET=full`. The worker rejects indexing, shell commands and
network operations. Authority manifests bind a digest at claim time.
External executors must enforce their own isolation.
See the [runtime guide](docs/long-horizon-runtime.md) and [tests](docs/testing.md).

## Runtime profiles

Choose the deployment, server features and agent tools independently.

| Control | Values | Purpose |
|---|---|---|
| `LEVARA_PROFILE` | `personal`, `solo_pro`, `team`, `enterprise` | Product and governance posture |
| `-profile` | `standalone`, `standalone-embed`, `full` | Functional server bootstrap |
| `LEVARA_MCP_TOOLSET` | `core`, `memory`, `workspace`, `ops`, `long-horizon`, `full` | MCP schema exposed to agents |

All four product profiles share one core engine.

| Product profile | Default shape | What it adds |
|---|---|---|
| **Personal** | SQLite, local files, local MCP, optional auth | Durable memory and workspace for one developer |
| **Solo Pro** | SQLite or PostgreSQL, sync, backups, optional S3-compatible storage | Several devices or a Mac/Pi setup |
| **Team** | PostgreSQL, required auth, shared workspace, per-agent credentials | Project sharing, ACL, audit and async jobs |
| **Enterprise** | PostgreSQL, tenant enforcement, central identity/audit boundaries | Governance and adapter-based integration |

`LEVARA_PROFILE_STRICT=1` checks required Team/Enterprise configuration before
opening listeners. Test identity provider connectivity in your deployment.

## Interfaces

| Surface | Default | Current contract | Best for |
|---|---:|---:|---|
| MCP Streamable HTTP (latest) | `/mcp/2026-07-28` | stateless, per-request metadata | Hermes and current MCP clients |
| MCP Streamable HTTP (legacy) | `/mcp` | session-based compatibility | Existing AI agents and IDE integrations |
| REST | `:8080` | [Generated route inventory](docs/api-contract.md) | WebUI, applications and operations |
| gRPC v1/v2 | `:50051` | v1 document upload, cognify and status, direct storage access | With auth enabled, document RPCs check JWT, tenant and document permissions. Raw storage requires an active superuser |
| CLI | local binaries | server, client, backup, contract and host tooling | Operators and automation |
| WebUI | `:3000` in development | Next.js application | Users, operators and reviewers |

Configure addresses, SQL and model endpoints using the
[deployment guide](docs/deployment.md).

## Operations and WebUI

Use the WebUI to manage the same data your agents access over MCP.

| Workflow | Screens |
|---|---|
| Knowledge | Datasets, collections, Cognify, search, chat and graph exploration |
| Memory | Memories, notebooks, memory behavior and scaffold proposals |
| Workspace | Manifest, artifacts, search, authoring, indexing jobs and audit |
| Operations | Dashboard, sync, analytics, administration and settings |

The operations API and MCP tools let you check service health, inspect recent
imports, retry failed indexing jobs and reconcile SQL records with vectors.
Track workspace changes, conflicts and sync status from the same server.
For ongoing operations, use Prometheus metrics, JSONL audit exports, backup
and restore procedures, and the macOS watchdog guide.

See [docs/webui-operations.md](docs/webui-operations.md) for setup, monitoring,
security notes, Playwright checks, and operational workflows.

## Security and enterprise boundaries

Use JWT or API keys for authentication. Tenant membership, dataset grants,
document permissions and workspace policies control access. `room` and
`hall` organize memory for search.

Enterprise identity covers LDAP with StartTLS, LDAPS, browser and bearer
OIDC, SAML SP, SCIM Users/Groups and SSO identity linking. Grant access to
a single document through REST, CLI or WebUI. Test sign-in and revocation
against your directory before rollout.
[Enterprise identity](docs/enterprise-identity.md) · [Document access](docs/document-management.md)

For offline use, configure local models and providers for embeddings,
extraction and LLM calls. Check tracing and sync destinations too.
Plan separate adapters for SIEM, KMS/BYOK, corporate object storage controls
and legal hold. See the [product ladder](docs/product-ladder.md) and
[profile presets](docs/profile-presets.md).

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

| Document | Purpose |
|---|---|
| [docs/api-contract.md](docs/api-contract.md) | Generated REST, gRPC, MCP and schema inventory |
| [docs/testing.md](docs/testing.md) | Results, reproduction commands and coverage limits |
| [docs/profile-presets.md](docs/profile-presets.md) | Runnable product-profile examples |
| [docs/product-ladder.md](docs/product-ladder.md) | Capability and enterprise boundary source of truth |
| [docs/product/unimplemented-roadmap.md](docs/product/unimplemented-roadmap.md) | Open acceptance items and decisions, with statuses |
| [docs/webui-operations.md](docs/webui-operations.md) | WebUI setup, monitoring and workflows |
| [docs/memory-workflow-skill.md](docs/memory-workflow-skill.md) | Install and operate the automatic Levara memory workflow skill |
| [docs/long-horizon-runtime.md](docs/long-horizon-runtime.md) | Task Runtime setup, lifecycle, evidence and recovery guide |

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md), keep public contract changes explicit,
and run the relevant gates before opening a pull request. Profile claims should
stay aligned with the product ladder. Regenerate and validate the canonical
contract for MCP, REST or gRPC changes.

## License

MIT. See [LICENSE](LICENSE).
