#!/usr/bin/env python3
"""Measure variant A before/after idle refresh, then kill disposable servers."""
import argparse
import concurrent.futures
import contextlib
import hashlib
import http.client
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import time

import project_idle as lab


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def wait_for(predicate):
    deadline = lab.clock() + 15
    while not predicate():
        require(lab.clock() < deadline, "barrier timeout")
        time.sleep(.01)


def search(s, project, k):
    return s.post("search", collection=project, vector=lab.vector(0), k=k)["results"]


def graph(work, name):
    return work / "data/bench/collections" / name / "hnsw.snapshot"


def coverage(path):
    return json.loads(path.read_bytes())["wal_prefix_bytes"]


def concurrent_reads(s):
    barrier = threading.Barrier(8, timeout=5)

    def read(_):
        barrier.wait()
        start = lab.clock()
        result = search(s, lab.ACTIVE, 5)
        require(result[0]["id"] == "marker0row0", result)
        return round(1000 * (lab.clock() - start), 3)

    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        return list(pool.map(read, range(8)))


def reopen(binary, work):
    path = graph(work, lab.ACTIVE)
    wal = path.with_name("meta.bin.wal").read_bytes()
    require(coverage(path) == 0, "fixture already covered")
    row = dict(wal_sha256=hashlib.sha256(wal).hexdigest(), wal_bytes=len(wal), rounds=[])
    with lab.serve(binary, work, "1s") as s:
        for i in range(3):
            start = lab.usage(s.pid)
            times = concurrent_reads(s)
            active = lab.usage(s.pid)
            old = path.stat()
            wait_for(lambda: (work / "log").read_text().count("idle eviction: native=1") > i)
            idle = lab.usage(s.pid)
            row["rounds"].append(dict(ms=times, cpu_ms=1000 * (active["cpu_s"] - start["cpu_s"]),
                                      eviction_cpu_ms=1000 * (idle["cpu_s"] - active["cpu_s"]),
                                      writes=idle["written"] - active["written"],
                                      replaced=old.st_ino != path.stat().st_ino,
                                      prefix=coverage(path), snapshot_bytes=path.stat().st_size))
        require(lab.inspect_server(s)["wals"] == 0, "WAL remained open")
    return row


def instrument(root):
    # Compile a test-only overlay. No fault injection switch in the shipped server.
    repo = Path(__file__).resolve().parents[1]
    src = repo / "internal/store/hnsw_snapshot.go"
    code = src.read_text()
    for phase, anchor in (("before", "if err := os.Rename(tmpName, snapshotPath);"),
                          ("after", "directory, err := os.Open(dir)")):
        require(code.count(anchor) == 1, "snapshot publication changed")
        code = code.replace(anchor, """
        if _, err := os.Stat("arm-PHASE"); err == nil && filepath.Base(dir) == "ledger" {
            if err := os.WriteFile("paused-PHASE", []byte("ready"), 0600); err != nil { panic(err) }
            select {}
        }
        """.replace("PHASE", phase) + anchor)
    overlay = root / "overlay.json"
    instrumented = root / "snapshot.go"
    instrumented.write_text(code)
    overlay.write_text(json.dumps({"Replace": {str(src): str(instrumented)}}))
    binary = root / "instrumented"
    subprocess.run(["go", "build", "-overlay", overlay, "-o", binary, "./cmd/server"], cwd=repo, check=True)
    return binary


def put(s, records):
    result = s.post("batch_insert", collection="ledger", records=[
        dict(id=key, vector=lab.vector(meta["n"] % 256), metadata=meta) for key, meta in records.items()])
    require(result["inserted"] == len(records) and result["failed"] == 0, result)


def interrupt_writers(s, expected):
    barrier = threading.Barrier(9, timeout=10)
    killing = threading.Event()
    ready = threading.Event()
    attempted = {}
    ack = {}

    def writer(i):
        barrier.wait()
        for j in range(128):
            if killing.is_set():
                return
            key = f"writer-{i}-{j}"
            attempted[key] = dict(n=256 + 128 * i + j, rev=1)
            try:
                put(s, {key: attempted[key]})
            except (ConnectionError, http.client.RemoteDisconnected):
                if not killing.is_set():
                    raise
                return
            ack[key] = attempted[key]
            if len(ack) >= 64:
                ready.set()

    def reader(_):
        barrier.wait()
        count = 0
        while not killing.is_set():
            try:
                require(search(s, "ledger", 5), "empty result under load")
            except (ConnectionError, http.client.RemoteDisconnected):
                if not killing.is_set():
                    raise
                break
            count += 1
        return count

    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        writers = [pool.submit(writer, i) for i in range(4)]
        readers = [pool.submit(reader, i) for i in range(4)]
        barrier.wait()
        completed = ready.wait(10)
        killing.set()
        s.crash()
        for w in writers:
            w.result()
        reads = sum(r.result() for r in readers)
    require(completed and reads > 0, "insufficient concurrent work")
    expected.update(ack)
    return dict(acks=len(ack), reads=reads), {k: v for k, v in attempted.items() if k not in ack}


def fault(binary, instrumented, work, phase, dsn):
    path = graph(work, "ledger")
    expected = {f"id{i}": dict(n=i, rev=1) for i in range(128)}
    extra, stats = {}, {}
    with lab.serve(instrumented if phase in ("before", "after") else binary, work, "1s", dsn) as s:
        put(s, expected)
        updates = {f"id{i}": dict(n=i+128, rev=2) for i in range(8)}
        put(s, updates)
        expected.update(updates)
        deleted = [f"id{i}" for i in range(8, 16)]
        response = s.post("delete", collection="ledger", ids=deleted)
        require(response["deleted"] == 8 and response["failed"] == 0, response)
        for key in deleted:
            del expected[key]
        require(coverage(path) == 0, "premature refresh")
        if phase in ("before", "after"):
            (work / ("arm-" + phase)).touch()
            wait_for(lambda: (work / ("paused-" + phase)).exists())
            s.crash()
        else:
            wait_for(lambda: "idle eviction: native=1" in (work / "log").read_text())
            require(coverage(path) > 0, "no refreshed snapshot")
            stats, extra = interrupt_writers(s, expected)
    wal = path.with_name("meta.bin.wal")
    prefix = coverage(path)
    require((prefix == 0) == (phase == "before"), "wrong publication phase")
    stats.update(phase=phase, prefix=prefix, wal=wal.stat().st_size, uncertain=len(extra),
                 live=len(expected), temp_files=len(list(path.parent.glob(".hnsw-snapshot-*"))))
    with lab.serve(binary, work, "5m", dsn) as s:
        start = lab.clock()
        hits = search(s, "ledger", len(expected) + len(extra) + 10)
        stats["recovery_ms"] = 1000 * (lab.clock() - start)
        actual = {r["id"]: r["metadata"] for r in hits}
        require(len(actual) == len(hits), "duplicate ID")
        missing = [k for k, v in expected.items() if actual.get(k) != v]
        require(not missing, f"{len(missing)} lost or incorrect acknowledged rows: {missing[:5]}")
        require(all(k in expected or extra.get(k) == v for k, v in actual.items()), "unexpected data")
        stats["uncertain_present"] = len(actual) - len(expected)
        require(lab.inspect_server(s)["wals"] == 1, "unrelated cold collection opened")
    return stats


def run(args, root):
    fixture = root / "fixture"
    lab.seed(args.before, fixture, 100)
    output = dict(sha256=[hashlib.sha256(p.read_bytes()).hexdigest() for p in (args.before, args.after)],
                  timings=[], crashes=[])
    for i in range(3):
        for mode in (["before", "after"] if i % 2 == 0 else ["after", "before"]):
            work = root / f"{mode}-{i}"
            shutil.copytree(fixture, work)
            row = reopen(getattr(args, mode), work)
            require([r["replaced"] for r in row["rounds"]] == [mode == "after", False, False], row)
            output["timings"].append(dict(mode=mode, **row))
            print(mode, [max(r["ms"]) for r in row["rounds"]], flush=True)
    instrumented = instrument(root)
    for engine in (["sqlite", "pg"] if lab.pgbin else ["sqlite"]):
        for i, phase in enumerate(["before", "after", "writes", "writes", "writes"]):
            work = root / f"{engine}-{i}"
            shutil.copytree(fixture, work)
            with (lab.postgres(work, args.after) if engine == "pg" else contextlib.nullcontext()) as dsn:
                row = fault(args.after, instrumented, work, phase, dsn)
                output["crashes"].append(dict(engine=engine, **row))
                print(engine, row, flush=True)
    return output


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "output"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--pgbin", type=Path)
    args = parser.parse_args()
    args.before, args.after = args.before.resolve(strict=True), args.after.resolve(strict=True)
    lab.pgbin = args.pgbin.resolve() if args.pgbin else None
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 14 * 2**30, "output or space")
    with tempfile.TemporaryDirectory(prefix="lev-recovery-", dir="/tmp") as tmp:
        result = run(args, Path(tmp))
        with args.output.open("x") as out:
            json.dump(result, out, indent=2)
            out.write("\n")
