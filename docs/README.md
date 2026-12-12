# Levara documentation

[Русский](README.ru.md) · [Project overview](../README.md) · [Troubleshooting](user/explainer.en.md#troubleshooting) · [Offline edition](#offline-edition)

Already connected? [Try two chats](user/explainer.en.md#memory-across-two-chats). Compare record IDs to check that your assistant retrieved the saved decision. No installation is needed for this exercise.

## Understand Levara

- [Levara in plain English](user/explainer.en.md) covers what survives a new chat and [when to read a source just once](user/explainer.en.md#one-question-and-three-sources).
- [Seven modes for one question](user/explainer.en.md#seven-search-modes) explains when to search by words, meaning or ask for a written answer.
- [Operating diagrams, RU](user/operating-modes.ru.md) show where data lives and what results mean.

## Use it

- [Upload and find a file](user/explainer.en.md#search-in-the-web-interface) → [check its version or share it, RU](user/document-management.md).
- [Let the assistant choose sources](user/memory-workflow-skill.md) → [verify its actions against examples, RU](user/features-guide.md).
- [Use Markdown workspaces, RU](developer/markdown-native-workspace.md) → [connect selected files, RU](developer/recipes/markdown-files-to-brain.md).
- [Resume a long-running task](user/long-horizon-runtime.md) → check steps, evidence and blockers.

## Connect it

| Goal | Guide |
|---|---|
| Run locally | [Installation and SQLite](user/getting-started.md) · [First memory](tutorials/01-first-memory.md) · [Setup in Russian](tutorials/00-getting-started-ru.md) |
| Connect Codex, Claude Code or Cursor | [Client setup](tutorials/02-agent-integration.md) · [Technical quick reference](user/explainer.en.md#technical-quick-reference) |
| Enable search | [Model integration, RU](developer/integrations.md) · [Ingestion API](tutorials/03-knowledge-base.md) · [AUTO, PRECISE and other strategies, RU](user/search-strategies-guide.md) |
| Integrate an application | [REST and MCP reference](developer/api-reference.md) · [API contract](api-contract.md) · [JSON](contract.json) |
| Connect working files | [Workspace deployment](operations/markdown-workspace-deployment-recipes.md) · [Git history, RU](developer/recipes/git-commits-to-brain.md) |

## Deploy for an organization

- [Choose a scale](user/explainer.en.md#from-one-person-to-an-organization) → [compare profiles](operations/profile-presets.md) → [deploy for a team](tutorials/04-team-deploy.md).
- [Onboard users](enterprise/team-onboarding.md) → [verify access and revocation, RU](testing/document-workflow-scenarios.md) → [configure corporate sign-in and groups, RU](enterprise/enterprise-identity.md).
- [Verify audit and storage, RU](enterprise/enterprise-storage-audit.md) → [restore from backup](operations/deployment.md#backup-and-recovery).
- [WebUI operations](operations/webui-operations.md) · [Scheduled jobs, RU](operations/cron-profiles.md) · [macOS watchdog](operations/macos-levara-watchdog.md).
- [Deployment guide](operations/deployment.md) · [Product ladder](architecture/product-ladder.md) · [Market segments](product/market-segments.md) · [Open work, RU](product/unimplemented-roadmap.md).

## Develop and maintain Levara

- [Compare capabilities](architecture/capability-map.md) with the [interface matrix, RU](product/capability-matrix.md) and [memory model, RU](product/memory-model.md).
- [Ingest a project](developer/project-ingest.md), [analyze code and Git](developer/code-git-knowledge.md) or [import a taxonomy](developer/taxonomy-import.md).
- [Constrain a task](developer/authority-manifests.md), [preview a memory commit, RU](developer/memory-commit.md) and [test a workspace flow, RU](user/markdown-workspace-user-scenarios.md).
- [Operate the encoder, RU](operations/embed-ops-runbook.md), [check a rollout](product/deploy-test-plan-2026-10-08.md) or [recover retired notebook data](operations/notebook-sunset.md).

### Architecture decisions

- [Graph layers, RU](architecture/adr/001-graph-layering.md) · [Product boundaries](architecture/adr/002-product-ladder-and-layering.md) · [SCIM, RU](architecture/adr/003-scim-http-surface.md)
- [Memory commit design](architecture/memory-commit-design.md) · [Resource governance, RU](architecture/resource-governance-spec.md) · [Storage evaluation](product/v3-storage-evaluation.md)
- [Subsystem requirements](../openspec/specs/) describe expected behavior. [Archived changes](../openspec/changes/archive/) preserve the proposals, decisions and verification records behind them.
- [Modernization study](../analysis/levara/MODERNIZATION_BRIEF.md) · [Business rules and data objects](../analysis/levara/BUSINESS_RULES.md) · [Functional audit, RU](product/functional-audit-2026-09-27.md)

## Offline edition

Open `levara-guide.html` in a browser. It includes both languages, starter scenarios, diagrams, troubleshooting and the technical quick reference. Links marked “online” lead to detailed material on GitHub. Running queries still requires access to your server.

To build it from this checkout, run the following command at the repository root using Python 3 and Pandoc 3.14 (tested version). No Levara data is needed.

```bash
python3 scripts/build_guide.py > levara-guide.html
```

## Evidence and document status

[Testing, RU](testing/README.md) lists dated observed results, commands, mocks, skipped
integrations and remaining acceptance work. [Document scenarios, RU](testing/document-workflow-scenarios.md)
map current behavior to tests and distinguish source inspection from live validation.
The [CI definition](../.github/workflows/go-ci.yml) describes gates, not their latest result.

Check the date and environment before comparing results. Architecture decision
records explain tradeoffs. Historical benchmarks describe the tested setup.

## Directory map

| Path | Contents |
|---|---|
| [`docs/user/`](user/) | First steps, search, documents and agent workflows |
| [`docs/tutorials/`](tutorials/) | Guided exercises from installation to team deployment |
| [`docs/developer/`](developer/) | APIs, integrations, access control and recipes |
| [`docs/operations/`](operations/) | Deployment, monitoring, recovery and model changes |
| [`docs/enterprise/`](enterprise/) | Team onboarding, identity, storage and audit |
| [`docs/architecture/`](architecture/) | Design proposals and architecture decisions |
| [`docs/testing/`](testing/README.md) | Test plans, measured results and known limitations |
| [`docs/product/`](product/) | Scope, roadmap, acceptance records and issue history |
| `docs/` | Both indexes, generated contracts, Swagger and documentation checks |

## Conventions

- `api-contract.md` and `contract.json` are generated. Edit the source and
  regenerate (`make contract-check` guards drift).
- Docs claiming runtime behavior should carry a `_Last verified: <date>_` note.
- Internal working documents (`docs/internal/`) and marketing materials
  (`docs/marketing/`) are local and excluded from publication.
