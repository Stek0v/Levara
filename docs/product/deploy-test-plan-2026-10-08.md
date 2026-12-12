# Levara post-deploy checks

Use this checklist for an authorized rollout. The [2026-10-08 record](#historical-baseline) shows how the inputs varied across three hosts. Capture them again before each rollout.

## Record the target

- Set `BASE_URL` to the reachable HTTP origin of the intended instance, including its port. Record the gRPC address if enabled, the active profile, authentication policy, model endpoints and which dependencies are required.
- Record `TARGET_REVISION`, the expected artifact SHA-256 for each architecture, the previous binary and its checksum, service manager, configuration backup, collection counts and expected record IDs. Keep credentials out of the report.
- Agree on a maintenance window, startup budget and rollback trigger from the latest measured cold start. Use separate disposable roots and credentials for writes, faults and load.
- From the intended client, check `curl -fsS "$BASE_URL/version"` and `curl -fsS "$BASE_URL/health"`. Supply credentials through the normal protected client configuration where required. See the [deployment guide](../operations/deployment.md).

## P0 — release acceptance on every deployment

1. **Provenance and process identity**
   - Compare the installed SHA-256 with the artifact baseline.
   - Require the `version` field of `/version` to equal `TARGET_REVISION` and `build_time` to be non-empty/non-`unknown`.
   - Verify one intended service-manager PID and listener; make sure eval/sandbox processes use their original ports.
   - DoD: all assertions pass twice, 20 seconds apart, with no PID or restart-counter change.

2. **Readiness and dependencies**
   - Require `/health` and `/metrics` HTTP 200.
   - Require `/health/details`: backend, configured database and embed are `connected`; collection count equals the baseline.
   - Check each required model endpoint and service unit. Report an optional external LLM outage separately from database or embedding failures.
   - DoD: no service restart, panic, fatal log entry or collection-count drift during a 10-minute observation.

3. **MCP transport and authentication**
   - Use stateless `/mcp/2026-07-28` with exact protocol metadata and matching `Mcp-Method`/`Mcp-Name` headers.
   - Public `server/discover` and `tools/list` must succeed; `set_context` must not be advertised.
   - Protected tool calls without/with invalid credentials must return the configured hidden denial (`404` on auth hosts). A valid admin credential performs one read-only `runtime_stats`/`doctor` call.
   - DoD: response/error shapes match the generated contract; no legacy session ID appears on the stateless endpoint.

4. **Read-only data verification**
   - Select one known collection per host and run deterministic search/recall queries with expected IDs/source evidence.
   - Compare collection and SQL metadata counts before and after.
   - DoD: expected records are returned and no count or metadata changes occur.

## P1 — security, isolation and persistence

5. **Tenant/owner/project isolation matrix**
   - In disposable tenants/projects, create admin, member A and member B credentials.
   - Verify REST owner hints cannot read/write another caller's memory or diary.
   - Verify gRPC and MCP enforce the same active user, tenant membership and superuser boundaries.
   - Verify imported private chats remain private; an administrator can grant project sharing to a colleague, revoke it, and revocation immediately removes REST/MCP/UI access.
   - Verify artifact/document reads require the same project/dataset grant and cannot bypass it through guessed IDs, stale sessions, owner fields or batch APIs.
   - Corner cases: trimmed agent names, empty tenant, historical anonymous diary owner, renamed identity, disabled user, revoked group, cross-tenant project ID, concurrent revoke/read.
   - DoD: every allow/deny cell matches policy; denial is terminal and never replaced by an automatic retry success.

6. **Write/read/reopen durability**
   - Use a deployment-specific disposable collection. Write single and batch records with string, byte, empty and near-limit metadata; verify parity before/after reopen.
   - Exercise delete, supersession, consolidation/revert and memory-index reconciliation with explicit cleanup.
   - Restart only inside an agreed maintenance window and verify acknowledged writes after an interrupted-tail fixture survive a second independent reopen.
   - DoD: no acknowledged write disappears; malformed/null snapshot inventories are rejected without replacing prior state.

7. **Sync between two authorized peers**
   - Use a unique fixture collection and explicit push/pull direction; vectors remain excluded unless deliberately requested.
   - Verify ownership/tenant metadata, idempotent replay, conflict handling and duplicate/supersession semantics.
   - Simulate an unreachable peer in isolation, then resume over the configured route.
   - DoD: both sides converge to the expected logical records with no cross-tenant exposure or unrelated collection change.

## P1 — restart and rollback gates

8. **Cold restart measurements**
   - Measure WAL replay and time to listener separately. Confirm readiness within the agreed budget after required dependencies become healthy.
   - On GPU hosts, verify model context size and available memory. On small boards, verify temperature, throttling and service order. Fail on out-of-memory errors or cascading restarts.
   - DoD: each host returns to its exact version/count baseline inside its measured maintenance budget and remains stable for 10 minutes.

9. **Rollback drill**
   - Restore only the timestamped binary backup created by this deployment, restart the same service manager, and verify old `/version`, health and collection counts.
   - Restore changed configuration only when covered by the rollback plan. Check hardware capacity before raising model context limits.
   - Roll forward again with the recorded SHA and repeat P0.
   - DoD: rollback and roll-forward are both reproducible without data restore, count drift or orphan listeners.

## P2 — load, soak and resource limits

10. **Representative load**
    - Run isolated read-heavy and mixed read/write profiles with fixed corpus/query digests; record throughput, error rate, p50/p95/p99, RSS, CPU and goroutines.
    - Record GPU memory when applicable, board temperature, throttling, swap and storage latency. Separate startup replay from steady-state latency.
    - For the [T29 workload](t29-target-load-plan-2026-10-07.md), use a warm heartbeat baseline of `500 RPS` for `60s`, achieved rate `>=98%`, errors `<=0.1%`, p95 `<200ms`; durable-audit run `500 RPS` for `600s` with the same rate/error gates and p95 overhead `<=2ms`; mixed heartbeat/recall/save for `120s` with each foreground p95 `<200ms` and errors `<=0.1%`; healthy backlog drain `<=300s`; owned server peak RSS `<=1GiB`.
    - DoD: zero correctness failures; all numeric gates hold without OOM, restart or unbounded memory growth. Preserve failed measurements instead of lowering a gate after execution.

11. **Soak and failure injection**
    - Four-hour steady read soak, then controlled embed/LLM unavailability, a restart of the disposable database, peer network interruption and sync retry.
    - Health details must distinguish optional-provider degradation from database/embed failure; recovery must not require manual data repair.
    - DoD: no data loss, restart loop, authorization weakening or stale private data after provider recovery.

## Execution order

Run P0 immediately and after every binary/config change. Run P1 isolation tests against disposable tenants and collections before enabling wider access. Schedule restart and rollback drills within the agreed window. Run P2 only after P0/P1 pass and retain the exact artifact SHA, fixture digest and environment snapshot with every result.

## Historical baseline

The following settings were recorded on 2026-10-08. They describe the original test plan only.

Target revision: `47a50e03e448bab0f6b12282ec2a7896ac63f143`

### Recorded host settings

| Environment | Artifact | Service | Data baseline | Dependency baseline |
|---|---|---|---|---|
| Local Mac arm64 | `dfe75f…efffad` | launchd `com.stek0v.levara`, HTTP `127.0.0.1:8081` | 326 collections | PostgreSQL, embed and LLM connected |
| `base` linux/amd64 | `502a43…136b3` | systemd `levara.service`, HTTP `127.0.0.1:8080`, gRPC `50051` | 114 collections | PostgreSQL, embed and LLM connected; Qwythos context 32768 |
| RPi5 linux/arm64 | `afa4b3…550723` | systemd `levara.service`, HTTP `0.0.0.0:8090` | 330 collections | SQLite and embed connected; external LLM unreachable during this check |

- Mac had an observed cold start of about 47 minutes, including replay of 962,786 records in `chat-imports` and the larger `chat-imports-v2` WAL. The plan allocated 60 minutes and required PostgreSQL and the LLM.
- The Linux GPU host had a five-minute readiness budget after its model services. Its Qwythos context was limited to 32768 by `zzzz-levara-stable.conf`. Returning to 65536 required a separate capacity check.
- The Pi had a five-minute budget, a temperature target below 80°C and `get_throttled=0x0`. The sync route used `ProxyJump base`. The wildcard address in the table denotes a bind address. Clients need a reachable host.
