#!/usr/bin/env python3
"""Lab-only Go overlay. Never enable tracing in the measured stock binaries."""
import argparse
import collections
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

from project_dense_cpu import latency
from project_dense_tiny import datasets, lab, mixed, opening, require, seed, sha, workload


def build(root, delay, *, wal_only=False, focus=None, pressure=False, slots=False):
    require(not pressure or (wal_only and focus and not delay), "pressure requires focused natural trace")
    overlay = {}

    def patch(file, changes):
        if slots and wal_only and file == "store/db.go":
            # One request at a time per WAL on the scale rig.
            changes = read_stages + [
                ("func (db *Levara) BatchInsert(records []BatchItem) []error {",
                 "func (db *Levara) BatchInsert(records []BatchItem) []error {\nvar queued, entered time.Time"),
                ("db.writes.enter()\n\t\tdefer db.writes.leave()\n\t}\n\t// Phase 0b:",
                 """queued = time.Now()
                    db.writes.enter()
                    entered = time.Now()
                    defer db.writes.leave()
                }
                // Phase 0b:"""),
                ("diskPrepped := make", "prep := time.Now()\ndiskPrepped := make"),
                ("// Phase 1: arena + WAL + index maps under db.mu.",
                 """println("trace stage", filepath.Base(filepath.Dir(db.wal.path)),
                     entered.Sub(queued).Nanoseconds(), time.Since(prep).Nanoseconds())"""),
            ]
        elif wal_only and file != "store/wal.go" and not (slots and file in ("store/lazy.go", "http/handler.go", "store/wal_sync_darwin.go")):
            return
        src = Path("internal", file).resolve()
        code = src.read_text()
        if '"time"' not in code:
            code = code.replace("import (", 'import (\n"time"', 1)
        for old, new in changes:
            require(code.count(old) == 1, f"unexpected {src.name} marker: {old}")
            code = code.replace(old, new)
        # Disk logging inside a store lock would perturb the very waits we measure.
        if file == "store/wal.go":
            code = code.replace("import (", 'import (\n"bytes"\n"fmt"\n"net/http"', 1)
            code += """
var traceOrigin = time.Now()
var traceMu sync.Mutex
var traceBuf bytes.Buffer
func LabTrace(args ...any) {
    traceMu.Lock()
    fmt.Fprintln(&traceBuf,args...)
    traceMu.Unlock()
}
func init() {
    http.HandleFunc("/debug/levtrace",func(w http.ResponseWriter,_ *http.Request){
        traceMu.Lock()
        defer traceMu.Unlock()
        traceBuf.WriteTo(w)
    })
}
"""
        if pressure and file == "store/wal.go":
            # Benchmark-only. Start after draining warm-up events, stop before
            # collecting traces. Scratch writes use the server's private cwd.
            code += """
func init() {
    var loadMu sync.Mutex
    var stop chan struct{}
    http.HandleFunc("/debug/levload",func(w http.ResponseWriter,r *http.Request){
        loadMu.Lock()
        defer loadMu.Unlock()
        if stop != nil {
            close(stop)
            pressureWorkers.Wait()
            stop = nil
        }
        mode := r.URL.Query().Get("load")
        if mode != "" {
            stop = make(chan struct{})
            for _, kind := range []string{"cpu","disk"} {
                if mode == kind || mode == "both" {
                    pressureWorkers.Add(1)
                    go pressureWorker(kind, stop)
                }
            }
        }
    })
}
var pressureWorkers sync.WaitGroup
func pressureWorker(kind string, done <-chan struct{}) {
    defer pressureWorkers.Done()
    var f *os.File
    var block [4096]byte
    if kind == "disk" {
        var err error
        f, err = os.CreateTemp(".", "scratch-*")
        if err != nil { panic(err) }
        defer os.Remove(f.Name())
        defer f.Close()
    }
    tick := time.NewTicker(5500*time.Microsecond)
    defer tick.Stop()
    for n := 0; n < 3000; n++ {
        select {
        case <-done:
            LabTrace("trace load", kind, n)
            return
        case <-tick.C:
        }
        if kind == "cpu" {
            start := time.Now()
            for time.Since(start) < 800*time.Microsecond {}
        } else {
            block[0] = byte(n)
            if _, err := f.Write(block[:]); err != nil { panic(err) }
            start := time.Now()
            if err := f.Sync(); err != nil { panic(err) }
            LabTrace("trace disk", "scratch", start.UnixNano(), 0, time.Since(start).Nanoseconds())
        }
    }
}
"""
        if focus is not None and file == "store/wal.go":
            code = code.replace("import (", 'import (\n"path/filepath"', 1)
            for op in ("pause", "disk", "group", "permit"):
                code = code.replace(f'println("trace {op}",', f'println("trace {op}", filepath.Base(filepath.Dir(wal.path)),')
        prefix = "store." if file.startswith("http/") else ""
        code = code.replace('println("trace ', prefix + 'LabTrace("trace ')
        dst = root / src.name
        dst.write_text(code)
        overlay[str(src)] = str(dst)

    # For adjacent projects, label each WAL and inject only on the chosen one.
    scope = ""
    pause = "time.Sleep(25*time.Millisecond)"
    if focus is not None:
        # At four writers and 512 requests even a perfect run has 128 groups.
        # Limit the injected pauses to the first 128 syncs for equal exposure.
        scope = f'filepath.Base(filepath.Dir(wal.path)) == {json.dumps(focus)} && wal.SyncCount() <= 128 && '
        pause = '''paused := time.Now()
            time.Sleep(25*time.Millisecond)
            println("trace pause", paused.UnixNano(), time.Since(paused).Nanoseconds())'''
    # The group flush now also returns the admission queue length.
    call = "err := wal.flushSync()"
    if "waiting, " + call in Path("internal/store/wal.go").read_text():
        call = "waiting, " + call
    # Keep the original trace format unless counting admission on the pressure rig.
    depth = ("waiting" if call.startswith("waiting") else "-1") + ", " if pressure else ""
    has_gate = "wal.syncs <-" in Path("internal/store/wal.go").read_text()
    sync_call = "err = wal.syncFile()" if "err = wal.syncFile()" in Path("internal/store/wal.go").read_text() else "err = wal.file.Sync()"
    split = "flushed := syncAt; syncAt = time.Now()" if has_gate else ""
    permit = ('if wal.syncs != nil { println("trace permit", flushed.UnixNano(), syncAt.Sub(flushed).Nanoseconds()) }'
              if has_gate else "")
    patch("store/wal.go", [
        ("type flushRequest struct {", "type flushRequest struct {\nqueued time.Time"),
        ("flushRequest{done: done}", "flushRequest{done: done, queued: time.Now()}"),
        ("\t" + call, f'''\tstart := time.Now()
        {call}
        println("trace group", start.UnixNano(), {depth}start.Sub(reqs[0].queued).Nanoseconds(), len(reqs))'''),
        ("err := wal.writer.Flush()", '''flush := time.Now()
        err := wal.writer.Flush()
        syncAt := time.Now()'''),
        (sync_call, f'''{split}
        if {str(delay).lower()} && {scope}wal.SyncCount()%8 == 0 {{ {pause} }}
        {sync_call}
        println("trace disk", traceOrigin.UnixNano()+flush.Sub(traceOrigin).Nanoseconds(), syncAt.Sub(flush).Nanoseconds(), time.Since(syncAt).Nanoseconds())
        {permit}'''),
    ])
    darwin = Path("internal/store/wal_sync_darwin.go")
    dispatch_call = "syncErr = fullsync.Sync(fd)"
    if slots and darwin.exists() and dispatch_call in darwin.read_text():
        patch("store/wal_sync_darwin.go", [
            (dispatch_call, 'submitted := time.Now()\n' + dispatch_call +
             '\nprintln("trace fullsync", time.Since(submitted).Nanoseconds())'),
        ])
    if slots and "s.expanded = true" in Path("internal/store/lazy.go").read_text():
        patch("store/lazy.go", [
            ("s.expanded = true", 's.expanded = true\nprintln("trace limit", 3, time.Now().UnixNano())'),
            ("s.expanded = false", 's.expanded = false\nprintln("trace limit", 2, time.Now().UnixNano())'),
        ])
    elif slots:
        patch("store/lazy.go", [
            ("if w.slots.demand.Add(1) == busyProjects+1 {",
             'if w.slots.demand.Add(1) == busyProjects+1 { println("trace limit", 3, time.Now().UnixNano())'),
            ("if w.slots.demand.Add(-1) != busyProjects {",
             'if w.slots.demand.Add(-1) == busyProjects { println("trace limit", 2, time.Now().UnixNano()) } else {'),
        ])
    read_stages = [
        ("db.pendingMu.RLock()\n\trecords := db.hnsw.Search", """locked := time.Now()
        db.pendingMu.RLock()
        graph := time.Now()
        records := db.hnsw.Search"""),
        ("db.mu.RLock()\n\tdefer db.mu.RUnlock()\n\tlocked := time.Now()", """begin := time.Now()
        db.mu.RLock()
        defer db.mu.RUnlock()
        locked := time.Now()"""),
        ("// Enrich from the same active revision", "enrich := time.Now()\n// Enrich from the same active revision"),
        ("return records\n}\n\n// Delete removes", """println("trace read",begin.UnixNano(),locked.Sub(begin).Nanoseconds(),graph.Sub(locked).Nanoseconds(),enrich.Sub(graph).Nanoseconds(),time.Since(enrich).Nanoseconds())
        return records
}

// Delete removes"""),
    ]
    patch("store/db.go", read_stages + [
        ("diskPrepped := make", "prep := time.Now()\ndiskPrepped := make"),
        ("// Phase 1: arena + WAL + index maps under db.mu.", "admit := time.Now()"),
        ("toIndex := make([]pendingItem", "held := time.Now()\ntoIndex := make([]pendingItem"),
        ("// Group commit: fsync outside db.mu lock\n\tif err := db.wal.FlushAsync(); err != nil {\n\t\tfor _, d := range committed {", """finish := time.Now()
        println("trace write",prep.UnixNano(),admit.Sub(prep).Nanoseconds(),held.Sub(admit).Nanoseconds(),finish.Sub(held).Nanoseconds())
        if err := db.wal.FlushAsync(); err != nil {
            for _, d := range committed {"""),
    ])
    patch("http/handler.go", [
        (f"func (h *Handler) {name}(c *fiber.Ctx) error {{",
         f'''func (h *Handler) {name}(c *fiber.Ctx) error {{
         started := time.Now()
         defer func(){{println("trace {name}",started.UnixNano(),time.Since(started).Nanoseconds())}}()''')
        for name in ("Search", "BatchInsert")
    ])
    # Handler timings exclude Fiber's access log, which writes after Next.
    if slots:
        boot = Path("cmd/server/bootstrap.go").resolve()
        src = boot.read_text()
        marker = "app.Use(logger.New(cfg))"
        require(src.count(marker) == 1, "access logger marker")
        dst = root / boot.name
        dst.write_text(src.replace(marker, """writeLog := logger.New(cfg)
        app.Use(func(c *fiber.Ctx) error {
            err := writeLog(c)
            if t, ok := c.Locals("labEnd").(time.Time); ok {
                store.LabTrace("trace access", c.Path(), time.Since(t).Nanoseconds())
            }
            return err
        })
        app.Use(func(c *fiber.Ctx) error {
            err := c.Next()
            c.Locals("labEnd", time.Now())
            return err
        })"""))
        overlay[str(boot)] = str(dst)
    path = root / "trace.json"
    path.write_text(json.dumps({"Replace": overlay}))
    binary = root / ("pressure" if pressure else "delayed" if delay else "natural")
    subprocess.run(["go", "build", "-overlay", path, "-o", binary, "./cmd/server"], check=True)
    return binary


def summary(log):
    cols = collections.defaultdict(list)
    reads, syncs, writes = [], [], []
    for line in log.splitlines():
        if not line.startswith("trace "):
            continue
        _, op, start, *data = line.split()
        t = int(start)
        x = list(map(int, data))
        names = {"read": ["db_wait", "pending_wait", "graph_merge", "enrich"],
                 "write": ["metadata", "admission", "locked_write"],
                 "group": ["queue"], "disk": ["buffer", "sync"]}.get(op, [op])
        for name, ns in zip(names, x):
            cols[name].append(ns / 1e6)
        if op == "read":
            reads.append((t, t+x[0]))
        if op == "disk":
            syncs.append((t+x[0], t+sum(x)))
        if op == "write":
            writes.append((t+x[0]+x[1], t+sum(x)))
    require(len(reads) == 128 and len(writes) == 64 and syncs, "incomplete trace")
    out = {k: dict(**latency(v), count=len(v), max_ms=round(max(v), 4),
                   over10=sum(x >= 10 for x in v)) for k, v in cols.items()}
    out["blocked"] = sum(b-a >= 1_000_000 for a, b in reads)
    out["overlap"] = sum(b-a >= 1_000_000 and any(max(a,c,e) < min(b,d,f)
                         for c,d in syncs for e,f in writes) for a,b in reads)
    return out


def read_control(root, src, binaries, probes, truth, writes):
    """Bracket concurrent writes by two read-only windows on the same live set."""
    for i in range(6):
        order = ["before", "after"] if i % 2 == 0 else ["after", "before"]
        for mode in order:
            with tempfile.TemporaryDirectory(dir=root) as tmp:
                work = Path(tmp) / "copy"
                shutil.copytree(src, work)
                with lab.serve(binaries[mode], work, "1s", dim=256) as s:
                    s.post("search", collection=lab.ACTIVE, vector=probes[0].tolist(), k=5)
                    windows = [mixed(s, probes, truth, writes, w, False) for w in (0, 2, 0)]
                require(all(x["hits"] == 640 for x in windows), "recall")
                lines = (work / "log").read_bytes().count(b"/api/v1/search")
                require(lines == 385, f"logged searches: {lines}")
                print(i+1, mode, [x["read"]["p95_ms"] for x in windows], flush=True)
                yield dict(pair=i+1, mode=mode, windows=windows, logged=lines)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "collections", "output"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--read-control", type=Path, metavar="AFTER", help="compare stock binaries without tracing")
    args = parser.parse_args()
    require(not args.output.exists(), "output exists")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-trace-") as tmp:
        root = Path(tmp)
        _, _, x = next(datasets(args.collections.resolve(strict=True), None))
        base, probes, truth, writes = workload(x, 128)
        src = root / "seed"
        seed(args.before.resolve(strict=True), src, base)
        if args.read_control:
            binaries = {"before": args.before.resolve(strict=True), "after": args.read_control.resolve(strict=True)}
            rows = list(read_control(root, src, binaries, probes, truth, writes))
            with args.output.open("x") as f:
                json.dump(rows, f, indent=2)
                f.write("\n")
            raise SystemExit(0)
        rows = []
        for delay in (False, True):
            binary = build(root, delay)
            for i in range(3 if delay else 6):
                with tempfile.TemporaryDirectory(dir=root) as work:
                    work = Path(work) / "copy"
                    shutil.copytree(src, work)
                    with lab.serve(binary, work, "1s", dim=256) as s:
                        opening(s, probes[0])
                        for writers in ((2, 4) if delay else (1, 2)):
                            lab.request(s.prof, "/debug/levtrace")
                            stats = mixed(s, probes, truth, writes, writers, False)
                            require(stats["hits"] == 640, "recall")
                            trace = summary(lab.request(s.prof, "/debug/levtrace")[0].decode())
                            rows.append(dict(delay=delay, run=i+1, writers=writers, sha256=sha(binary),
                                             trace=trace, client=stats))
                            print(delay, i+1, writers, trace["blocked"], trace["overlap"],
                                  trace["sync"]["max_ms"], flush=True)
        with args.output.open("x") as f:
            json.dump(rows, f, indent=2)
            f.write("\n")
