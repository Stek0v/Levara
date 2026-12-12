# Levara documentation

[Русский](README.ru.md) · [Project overview](../README.md) · [Troubleshooting](explainer.en.md#troubleshooting) · [Offline edition](#offline-edition)

Already connected? [Try two chats](explainer.en.md#memory-across-two-chats). Compare record IDs to check that your assistant retrieved the saved decision. No installation is needed for this exercise.

## Understand Levara

- [Levara in plain English](explainer.en.md) covers what survives a new chat and [when to read a source just once](explainer.en.md#one-question-and-three-sources).
- [Seven modes for one question](explainer.en.md#seven-search-modes) explains when to search by words, meaning or ask for a written answer.
- [Operating diagrams, RU](operating-modes.ru.md) show where data lives and what results mean.

## Use it

- [Upload and find a file](explainer.en.md#search-in-the-web-interface) → [check its version or share it, RU](document-management.md).
- [Let the assistant choose sources](memory-workflow-skill.md) → [verify its actions against examples, RU](features-guide.md).
- [Use Markdown workspaces, RU](markdown-native-workspace.md) → [connect selected files, RU](recipes/markdown-files-to-brain.md).
- [Resume a long-running task](long-horizon-runtime.md) → check steps, evidence and blockers.

## Connect it

| Goal | Guide |
|---|---|
| Run locally | [Installation and SQLite](getting-started.md) · [First memory](tutorials/01-first-memory.md) · [Setup in Russian](tutorials/00-getting-started-ru.md) |
| Connect Codex, Claude Code or Cursor | [Client setup](tutorials/02-agent-integration.md) · [Technical quick reference](explainer.en.md#technical-quick-reference) |
| Enable search | [Model integration, RU](integrations.md) · [Ingestion API](tutorials/03-knowledge-base.md) · [AUTO, PRECISE and other strategies, RU](search-strategies-guide.md) |
| Integrate an application | [REST and MCP reference](api-reference.md) · [API contract](api-contract.md) · [JSON](contract.json) |
| Connect working files | [Workspace deployment](markdown-workspace-deployment-recipes.md) · [Recipes, RU](recipes/) |

## Deploy for an organization

- [Choose a scale](explainer.en.md#from-one-person-to-an-organization) → [compare profiles](profile-presets.md) → [deploy for a team](tutorials/04-team-deploy.md).
- [Onboard users](team-onboarding.md) → [verify access and revocation, RU](document-workflow-scenarios.md) → [configure corporate sign-in and groups, RU](enterprise-identity.md).
- [Verify audit and storage, RU](enterprise-storage-audit.md) → [restore from backup](deployment.md#backup-and-recovery).
- [WebUI operations](webui-operations.md) · [Scheduled jobs, RU](cron-profiles.md) · [macOS watchdog](macos-levara-watchdog.md).
- [Deployment guide](deployment.md) · [Product ladder](product-ladder.md) · [Market segments](product/market-segments.md) · [Roadmap snapshot, RU](product/unimplemented-roadmap.md).

## Offline edition

Open `levara-guide.html` in a browser. It includes both languages, starter scenarios, diagrams, troubleshooting and the technical quick reference. Links marked “online” lead to detailed material on GitHub. Running queries still requires access to your server.

To build it from this checkout, run the following command at the repository root using Python 3 and Pandoc 3.14 (tested version). No Levara data is needed.

```bash
python3 scripts/build_guide.py > levara-guide.html
```

## Evidence and document status

[Testing, RU](testing.md) lists dated observed results, commands, mocks, skipped
integrations and remaining acceptance work. [Document scenarios, RU](document-workflow-scenarios.md)
map current behavior to tests and distinguish source inspection from live validation.
The [CI definition](../.github/workflows/go-ci.yml) describes gates, not their latest result.

Check the date and environment before comparing results. Architecture decision
records explain tradeoffs. Historical benchmarks describe the tested setup.

## Directory map

| Path | Contents |
|---|---|
| `docs/*.md` (this level) | User-facing and operator-facing documentation |
| `docs/tutorials/` | Step-by-step learning paths |
| `docs/recipes/` | Short task-specific integration recipes |
| `docs/product/` | Market segments and product analysis |
| `docs/adr/` | Architecture decision records |
| `docs/internal/`, `docs/marketing/` | Local-only (gitignored): internal working notes and marketing materials |
| `docs/swagger.*`, `docs/contract.json` | Generated API contract artifacts (do not hand-edit) |

## Conventions

- `api-contract.md` / `contract.json` are generated; edit the source and
  regenerate (`make contract-check` guards drift).
- Docs claiming runtime behavior should carry a `_Last verified: <date>_` note.
- Internal working documents (`docs/internal/`) and marketing materials
  (`docs/marketing/`) are gitignored — they live locally and are not part of
  the published documentation.
