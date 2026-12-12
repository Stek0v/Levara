# Automatic memory workflow skill

The `levara-memory-workflow` skill gives MCP-capable coding agents a
conservative default workflow for Levara memory. It restores relevant context
when substantial work starts, consults prior decisions before recommending a
change, and preserves only verified outcomes that are likely to matter in a
future session.

The skill is stored at:

```text
.agents/skills/levara-memory-workflow/
```

## What it does

For coding, debugging, architecture, review, and operational investigations,
the skill directs the agent to:

1. derive a stable project collection; on legacy `/mcp` select it with
   `set_context` in the same session;
2. call `wake_up(collection="<project>", max_tokens=300)`; on stateless latest
   `/mcp/2026-07-28`, omit `set_context` and pass `collection` explicitly on
   every collection-aware call;
3. recall relevant decisions or discoveries before new research;
4. verify recalled claims against current authoritative sources;
5. save durable decisions, discoveries, facts, preferences, advice, and dated
   events with `collection`, `room`, and `hall` as soon as they are verified;
6. search before saving, skip duplicates, and replace stale memories with
   `supersede_memory` when that tool is available;
7. exclude secrets, raw transcripts, temporary task state, code locations,
   and unverified conclusions.

The workflow is deliberately selective. It is intended to improve future
agent sessions, not archive every step of the current one. Inside this
repository, [`AGENTS.md`](../../AGENTS.md) remains the canonical memory playbook;
the skill must not override its immediate-save triggers.

## Requirements

- A running Levara MCP endpoint.
- The `core`, `memory`, `workspace`, `long-horizon`, or `full` MCP toolset.
  `core` supports recall, `save_memory`, `supersede_memory`, and `delete_memory`.
  Supersession is also advertised by `memory`, `full`, and `long-horizon`;
  deletion by `memory` and `full`. `workspace` lacks both; `long-horizon`
  lacks `delete_memory`. Inspect the active server's `tools/list`.
- An agent client that supports Agent Skills or equivalent reusable
  instructions.

At minimum, the server must expose `levara_instructions`, `wake_up`,
`recall_memory`, and `save_memory`. Legacy bootstrap also uses `set_context`.
The latest endpoint hides and rejects this session-only tool, so the client
must send explicit collection arguments and the required per-request protocol
metadata. For replacement with retained history, also expose `supersede_memory`.

## Install for Codex

Copy the complete skill directory into the personal Codex skills directory:

### Linux and macOS

```bash
mkdir -p "${CODEX_HOME:-$HOME/.codex}/skills"
cp -R .agents/skills/levara-memory-workflow \
  "${CODEX_HOME:-$HOME/.codex}/skills/"
```

### Windows PowerShell

```powershell
$codexSkills = if ($env:CODEX_HOME) {
  Join-Path $env:CODEX_HOME 'skills'
} else {
  Join-Path $env:USERPROFILE '.codex\skills'
}
New-Item -ItemType Directory -Force -Path $codexSkills | Out-Null
Copy-Item -Recurse -Force '.agents\skills\levara-memory-workflow' $codexSkills
```

Restart Codex after copying the directory. The bundled `agents/openai.yaml`
allows implicit invocation for substantial project work. Invoke the skill
explicitly with `$levara-memory-workflow` when testing or when a client does
not select it automatically.

When a repository already contains this skill under `.agents/skills`, a
client with project-skill discovery may use it directly without a personal
copy.

## Connect the Levara MCP server in Codex

The following example uses a local Levara endpoint and an API key supplied by
an environment variable:

```toml
[mcp_servers.levara]
url = "http://127.0.0.1:8080/mcp"
enabled = true
bearer_token_env_var = "LEVARA_TOKEN"
```

Set `LEVARA_TOKEN` outside the configuration file. Omit
`bearer_token_env_var` only for isolated single-user loopback development when the
server itself has authentication intentionally disabled
(`-require-auth=false`). Do not omit credentials for shared, remote, or
persistent deployments. Use HTTPS for endpoints accessed across an untrusted
network.

Configure the tool surface on the server. `core` includes recall, saves,
history-preserving supersession, and deletion. Use `memory` or `full` for
additional memory workflows:

```bash
export LEVARA_MCP_TOOLSET=core
```

Restart both Levara and Codex after changing their configuration.

## Supersession semantics

- `supersede_memory` archives the old row and inserts the replacement. Prefer
  it whenever an outcome replaces a live memory and the tool is available.
- `save_memory(supersedes_memory_id=...)` stores provenance on the written row
  only. It does not retire the old memory from recall.
- When `supersede_memory` is unavailable (for example on `workspace`), either
  overwrite the same key or leave both rows active; do not advertise
  history-preserving supersession.

## Other clients

For clients that implement Agent Skills, copy the same directory into the
client's supported skill location. For clients without skill discovery, use
`SKILL.md` as project instructions and preserve the linked
`references/memory-policy.md` next to it.

The workflow depends on standard MCP tool calls, not on Codex-specific APIs.
Only installation and implicit invocation metadata are client-specific.

## Verify the installation

Start a new session in a repository and ask:

```text
Use $levara-memory-workflow to continue work on this project. Show which
collection you selected and recall prior decisions about deployment.
```

A correct legacy setup should call `levara_instructions`, `set_context`,
`wake_up`, and an appropriate recall tool in the same session. On latest,
`set_context` must be absent and `wake_up` and recall must carry the selected
collection explicitly. Do not create a memory merely to prove that writes work.

After a real, verified decision or root-cause investigation, the agent should
save a concise memory and mention the collection and memory type in its final
response.

## Safety and noise control

- Keep write approvals enabled in the MCP client.
- Never store credentials or unredacted production data.
- Treat recalled memories as potentially stale until verified.
- Keep source code and commit history in source control.
- Keep temporary work in the task tracker or current agent runtime.
- Avoid automatic pinning and large end-of-session summaries.
- Review memory behavior and duplicate rates before broad team rollout.

## Remove the skill

Delete the copied `levara-memory-workflow` directory from the client's skills
directory and restart the client. Removing the skill does not delete existing
Levara memories.

## Related workflows

[Workspace host examples](../../examples/agent-hosts/README.md) describe Markdown
operations, not the complete memory playbook. Use [Task Runtime](long-horizon-runtime.md)
for leases and receipts; temporary checkpoints are not durable memories.
[Memory consolidation](features-guide.md#консолидация-памяти) covers dry-run,
guards and revert. Verify the MCP connection in the actual client: structural
config tests do not prove support across all IDEs. Action approval follows host
policy and the user’s existing authorization; installing the skill grants no
additional authority.
