# Task Runtime lease model in Blood

The model covers one task, one step, and two workers. It explores both possible
initial holders and all enabled transitions through expiry, reclaim by the
other worker, and at most one new receipt per claim. Expiry is a logical event.
Claim, expiry observation, and receipt admission are atomic model transitions.
Each receipt carries the worker and the attempt that produced it.

## Run

Use Blood **0.0.30** with its bundled standard library. From this directory run:

```sh
blood pkg fetch
blood check
blood lint
blood test --show-output
```

The pinned `verify` package explores 25 states and 24 edges. The tests also
check that the replacement can write a receipt and that removing the binding
to the current lease produces a four-action witness: A claims, A's lease
expires, B claims, A writes with attempt 1.

## Comparison with Go

- [Claim and reclaim](../../pkg/mcp/tool_task.go#L391) replace an expired lease
  within the claim transaction and increment the attempt. The
  [worker](../../pkg/mcp/task_worker.go#L344) uses a fresh actor identity for each
  claim.
- [Receipt admission](../../pkg/mcp/tool_task.go#L617) matches the exact task,
  step, actor and unexpired lease. It also checks the captured attempt when
  executing with a `TaskExecution` and rechecks the live lease and active step
  before insertion.
- [Natural reclaim](../../internal/http/task_process_authority_test.go#L390)
  checks that the old actor is refused even with the current task version and
  that the receipt ledger stays empty. [Executor recovery](../../internal/http/task_executor_process_recovery_test.go#L106)
  checks that the restarted worker records exactly one passing receipt from
  attempt 2. [Delayed executor](../../pkg/mcp/task_executor_test.go#L75) checks
  the equivalent rejection after a release and new claim.

The Blood proof covers new step-bound receipt writes in this finite model.
The Go tests cover the actual transactions and real timer expiry on SQLite
and PostgreSQL. Manual receipts without a step binding and replay of previously
committed requests are outside the modeled operation.

To rerun the Go checks from the repository root, set
`LEVARA_TEST_POSTGRES_DSN` to an isolated PostgreSQL test database. SQLite
fixtures open automatically.

```sh
go test ./internal/http -count=1 -run '^TestTask(IndependentProcessLeaseWinnerAndNaturalReclaim|ExecutorIndependentProcessCrashBeforeReceiptNaturalRecovery)$'
go test ./pkg/mcp -count=1 -run '^TestTaskExecutorReceiptRejectsReplacedLease$'
```
