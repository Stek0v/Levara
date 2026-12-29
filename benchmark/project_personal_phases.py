#!/usr/bin/env python3
"""Build a diagnostic Personal server with a temporary Go overlay. No production hooks."""

from collections import defaultdict
import hashlib
import json
from time import perf_counter_ns
from unittest.mock import patch
from pathlib import Path
import subprocess
import sys
import tempfile

import project_personal_migration as migration
from project_personal_mixed import N, report

ROOT = Path(__file__).resolve().parents[1]
LAB = r"""
package phases

import (
    "context"
    "database/sql"
    "fmt"
    "os"
    "sync/atomic"
    "time"
)

type key struct{}
var seq, flushes atomic.Uint64
func Stall(id string) {
    if id != "" && flushes.Add(1)%100 == 0 { time.Sleep(400*time.Millisecond) }
}
var start = time.Now()
var pid = os.Getpid()
var reader, writer atomic.Pointer[string]

func SQLite(db *sql.DB) {
    var page, threshold, sync int
    for name, dst := range map[string]*int{"page_size":&page,"wal_autocheckpoint":&threshold,"synchronous":&sync} {
        if err := db.QueryRow("PRAGMA "+name).Scan(dst); err != nil { panic(err) }
    }
    fmt.Fprintf(os.Stderr, "LVDB %d %d %d %d\n", pid, page, threshold, sync)
}
func Checkpoint(t int64) {
    fmt.Fprintf(os.Stderr, "LVCK %d %d %d\n", pid, t, Now()-t)
}
func With(ctx context.Context, id string) context.Context { return context.WithValue(ctx, key{}, id) }
func ID(ctx context.Context) string { id, _ := ctx.Value(key{}).(string); return id }
func New(ctx context.Context) context.Context { return With(ctx, fmt.Sprintf("r%d", seq.Add(1))) }
func Now() int64 { return time.Since(start).Nanoseconds() }
func End(id, phase string, t int64) {
    if id != "" { fmt.Fprintf(os.Stderr, "LVPH %d %s %s %d %d\n", pid, id, phase, t, Now()-t) }
    if phase == "commit" {
        if f, err := os.Stat("data/levara.db-wal"); err == nil {
            fmt.Fprintf(os.Stderr, "LVFILE %d %d\n", pid, f.Size())
        }
    }
}
func Span(id, phase string) func() {
    t := Now()
    return func(){ End(id, phase, t) }
}

// The stand has one synchronous reader and Personal reserves a single
// SQLite writer through each vector effect. Fail on ambiguous attribution.
func Hold(id string, read bool) func() {
    slot := &writer
    if read { slot = &reader }
    if !slot.CompareAndSwap(nil, &id) { panic("overlapping attribution") }
    return func(){ slot.Store(nil) }
}
func Current(read bool) string {
    slot := &writer
    if read { slot = &reader }
    if p := slot.Load(); p != nil { return *p }
    return ""
}
"""


def build(dest, client_ids=False, stall=False):
    with tempfile.TemporaryDirectory() as tmp:
        overlay = {}

        def add(path, source):
            f = Path(tmp) / f"{len(overlay)}.go"
            f.write_text(source)
            overlay[str(ROOT / path)] = str(f)

        def patch(path, *edits):
            s = (ROOT / path).read_text()
            for old, new in (
                (
                    "import (",
                    'import (\n phases "github.com/stek0v/levara/internal/phases"',
                ),
                *edits,
            ):
                if s.count(old) != 1:
                    raise RuntimeError((path, old, s.count(old)))
                s = s.replace(old, new)
            add(path, s)

        def timed(line, name, ctx="ctx"):
            return (
                line,
                f'end{name} := phases.Span(phases.ID({ctx}), "{name}")\n{line}\nend{name}()',
            )

        add("internal/phases/lab.go", LAB)
        patch(
            "cmd/server/bootstrap.go",
            (
                "if err := bindPersonalDB(db);",
                "phases.SQLite(db)\nif err := bindPersonalDB(db);",
            ),
        )
        checkpoint = "cmd/server/personal_checkpoint.go"
        if client_ids and (ROOT / checkpoint).exists():
            patch(
                checkpoint,
                (
                    "var busy, frames, copied int",
                    "started := phases.Now()\nvar busy, frames, copied int",
                ),
                (
                    "if err != nil && ctx.Err() == nil {",
                    "phases.Checkpoint(started)\nif err != nil && ctx.Err() == nil {",
                ),
            )
        check = "repeatSave := h.memoryKeyExists(ctx, args)"
        lookup = (
            [timed(check, "lookup")]
            if check in (ROOT / "internal/http/mcp.go").read_text()
            else []
        )
        patch(
            "internal/http/mcp.go",
            *lookup,
            (
                "toolCtx := c.UserContext()",
                (
                    """toolCtx := phases.With(c.UserContext(), "r"+string(req.ID))"""
                    if client_ids
                    else "toolCtx := phases.New(c.UserContext())"
                )
                + """
              defer phases.Span(phases.ID(toolCtx), params.Name)()
              if params.Name == "recall_memory" { defer phases.Hold(phases.ID(toolCtx), true)() }""",
            ),
        )
        patch(
            "internal/http/mcp_palace.go",
            timed("unlock, err := h.cfg.lockMemoryWriter(ctx)", "admission"),
        )
        patch(
            "pkg/mcp/tool_save_recall_memory.go",
            (
                "tx, err := db.BeginTx(ctx, nil)",
                "sqlStart := phases.Now()\ntx, err := db.BeginTx(ctx, nil)",
            ),
            (
                "err = tx.Commit()",
                """phases.End(phases.ID(ctx), "sql_write", sqlStart)
              endCommit := phases.Span(phases.ID(ctx), "commit")
              err = tx.Commit()
              endCommit()""",
            ),
            timed(
                "vec, version, err := embedForCollection(ctx, deps, sidecar, query, true)",
                "embedding",
            ),
            timed(
                "results, err := searchEmbeddedCollection(deps, sidecar, vec, recallMemoryVectorTopK, version)",
                "search",
            ),
            (
                "sqlStr := fmt.Sprintf(`WITH candidates(candidate_id)",
                """sqlStart := phases.Now()
              sqlStr := fmt.Sprintf(`WITH candidates(candidate_id)""",
            ),
            (
                "// A save can commit between",
                """phases.End(phases.ID(ctx), "hydrate", sqlStart)
              // A save can commit between""",
            ),
        )
        patch(
            "pkg/mcp/tool_delete_memory.go",
            (
                "tx, actor, policy, err := beginMemoryDelete(ctx, deps)",
                """sqlStart := phases.Now()
              tx, actor, policy, err := beginMemoryDelete(ctx, deps)""",
            ),
            (
                "if err := tx.Commit(); err != nil {",
                """phases.End(phases.ID(ctx), "sql_write", sqlStart)
              defer phases.Span(phases.ID(ctx), "commit")()
              if err := tx.Commit(); err != nil {""",
            ),
        )
        patch(
            "cmd/server/personal_index.go",
            (
                "ids := make([]string, len(hits))",
                """defer phases.Span(phases.Current(true), "filter")()
              ids := make([]string, len(hits))""",
            ),
        )
        patch(
            "pkg/embed/client.go",
            timed("release, err := c.acquireGate(ctx)", "gate"),
            timed("resp, err := c.httpClient.Do(req)", "http"),
        )
        patch(
            "pkg/memoryindex/outbox.go",
            (
                "EnqueueTx(ctx context.Context, tx *sql.Tx, j Job) (Job, error) {",
                """EnqueueTx(ctx context.Context, tx *sql.Tx, j Job) (queued Job, failure error) {
               enq := phases.Now()
               defer func(){ if failure == nil { phases.End(queued.ID, "link_"+phases.ID(ctx), enq) } }()""",
            ),
        )
        worker = "internal/http/memory_index_worker.go"
        split = "executeIndexEffect(" in (ROOT / worker).read_text()
        execute = (
            "err = executeIndexEffect(" if split else "err = executeMemoryIndexJob("
        )
        finish = (
            "if err == nil && published.Valid {"
            if split
            else "return cfg.MemoryIndexOutbox.Finish(ctx, job,"
        )
        delete = (
            "return cfg.Collections.DeletePublished("
            if split
            else "return cfg.Collections.Delete("
        )
        insert = (
            "hook, err := cfg.Collections.InsertPublished("
            if split
            else "hook, err := cfg.Collections.InsertDeferredHookWithVersion("
        )
        patch(
            worker,
            (
                "job, ok, err := cfg.MemoryIndexOutbox.Claim(ctx)",
                """claimed := phases.Now()
              job, ok, err := cfg.MemoryIndexOutbox.Claim(ctx)
              if ok { phases.End(job.ID, "claim", claimed) }""",
            ),
            (
                execute,
                'ctx = phases.With(ctx, job.ID)\ndefer phases.Span(job.ID, "job")()\n'
                + execute,
            ),
            (finish, 'defer phases.Span(job.ID, "finish")()\n' + finish),
            timed(
                'vec, err := client.EmbedSingle(embedCtx, key+" "+value)', "document"
            ),
            (delete, "defer phases.Hold(job.ID, false)()\n" + delete),
            (insert, "defer phases.Hold(job.ID, false)()\n" + insert),
        )
        patch(
            "internal/store/wal.go",
            (
                "type flushRequest struct {",
                "type flushRequest struct {\nphaseID string",
            ),
            (
                "done := make(chan error, 1)",
                """id := phases.Current(false)
              defer phases.Span(id, "wal")()
              done := make(chan error, 1)""",
            ),
            ("flushRequest{done: done}", "flushRequest{done: done, phaseID: id}"),
            (
                "waiting, err := wal.flushSync()",
                "waiting, err := wal.flushSync(reqs...)",
            ),
            (
                "func (wal *WAL) flushSync()",
                "func (wal *WAL) flushSync(group ...flushRequest)",
            ),
            (
                "err = wal.syncFile()",
                """synced := phases.Now()
              """
                + (
                    "if len(group)>0 { phases.Stall(group[0].phaseID) }\n"
                    if stall
                    else ""
                )
                + """err = wal.syncFile()
              for _, req := range group { phases.End(req.phaseID, "sync", synced) }""",
            ),
        )
        path = Path(tmp) / "overlay.json"
        path.write_text(json.dumps({"Replace": overlay}))
        subprocess.run(
            ["go", "build", "-overlay", path, "-o", dest, "./cmd/server"],
            cwd=ROOT,
            check=True,
        )


def traces(lines, cycles):
    # Store only synthetic sequence numbers, never request text or row identifiers.
    processes = defaultdict(dict)
    configs, sizes = {}, defaultdict(int)
    checkpoints = defaultdict(list)
    for line in lines:
        if line.startswith("LVCK "):
            _, pid, start, duration = line.split()
            checkpoints[pid].append([int(start) // 1000, int(duration) // 1000])
        if line.startswith("LVDB "):
            _, pid, *values = line.split()
            configs[pid] = dict(
                zip(
                    ("page_bytes", "checkpoint_pages", "synchronous"),
                    map(int, values),
                    strict=True,
                )
            )
        if line.startswith("LVFILE "):
            _, pid, size = line.split()
            sizes[pid] = max(sizes[pid], int(size))
        if not line.startswith("LVPH "):
            continue
        _, pid, key, phase, start, duration = line.split()
        record = processes[pid].setdefault(key, {})
        if phase in record:
            raise ValueError(f"duplicate span {phase}")
        record[phase] = [int(start) // 1000, int(duration) // 1000]
    runs = []
    for pid, records in processes.items():
        if not any("recall_memory" in r for r in records.values()):
            continue
        requests = {k: v for k, v in records.items() if k.startswith("r")}
        for key, spans in records.items():
            if key.startswith("r"):
                continue
            (link,) = [name for name in spans if name.startswith("link_")]
            parent = requests[link[5:]]
            if "enqueue" in parent:
                raise ValueError("ambiguous job")
            parent["enqueue"] = spans.pop(link)
            parent.update({"bg_" + name: v for name, v in spans.items()})
        rows = []
        for key, spans in requests.items():
            (op,) = [
                name
                for name in ("recall_memory", "save_memory", "delete_memory")
                if name in spans
            ]
            needed = (
                {"embedding", "gate", "http", "search", "filter", "hydrate"}
                if op == "recall_memory"
                else {
                    "admission",
                    "sql_write",
                    "commit",
                    "enqueue",
                    "bg_claim",
                    "bg_job",
                    "bg_wal",
                    "bg_sync",
                    "bg_finish",
                }
            )
            if op == "save_memory":
                needed.update(("bg_document", "bg_http", "bg_gate"))
            if missing := needed.difference(spans):
                raise ValueError((key, op, missing))
            rows.append(dict(id=int(key[1:]), op=op, total=spans.pop(op), **spans))
        if (
            len(rows) != 160 * cycles
            or sum(row["op"] == "recall_memory" for row in rows) != 32 * cycles
        ):
            raise ValueError("missing requests")
        if not sizes[pid]:
            raise ValueError("missing SQLite WAL size")
        runs.append(
            dict(
                sqlite=configs[pid],
                peak_wal_bytes_at_commit=sizes[pid],
                checkpoints=checkpoints[pid],
                requests=sorted(rows, key=lambda row: row["id"]),
            )
        )
    if len(runs) != 2:
        raise ValueError("expected two worker traces")
    return runs


def run(before, after, weights, cache, output, cycles, observe=None):
    # Replay serves documents locally. A single foreground reader calls
    # the real model synchronously. Check cardinality before zipping.
    model_us = []
    post = migration.post

    def measured(port, texts):
        start = perf_counter_ns()
        results = post(port, texts)
        model_us.append((perf_counter_ns() - start) // 1000)
        return results

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-ph-") as tmp:
        root = Path(tmp).resolve()
        with patch.object(migration, "post", measured):
            report(
                root,
                before,
                after,
                weights,
                cache,
                root / "summary.json",
                cycles=cycles,
                persistent=True,
                observe=observe,
            )
        result = json.loads((root / "summary.json").read_text())
        result["phases_sha256"] = hashlib.sha256(
            Path(__file__).read_bytes()
        ).hexdigest()
        result["units"] = (
            "spans [process-relative start us, duration us], model_us scalar"
        )
        with (root / "log").open() as f:
            details = traces(f, cycles)
        reads = [
            r for d in details for r in d["requests"] if r["op"] == "recall_memory"
        ]
        for row, us in zip(reads, model_us, strict=True):
            row["model_us"] = us
        for summary, detail in zip(result["runs"], details, strict=True):
            summary.update(detail)
        with output.open("x") as f:
            json.dump(result, f, separators=(",", ":"))


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "build":
        build(Path(sys.argv[2]).resolve())
    else:
        before, after, weights, output = (Path(arg).resolve() for arg in sys.argv[1:5])
        with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-vec-") as tmp:
            migration.precompute(Path(tmp), weights, N)
            run(before, after, weights, Path(tmp), output, int(sys.argv[5]))
