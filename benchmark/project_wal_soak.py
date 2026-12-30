#!/usr/bin/env python3
"""macOS lab: correlate WAL group timings with an independent wake-up probe."""
import argparse
import concurrent.futures
import contextlib
import ctypes
import json
import multiprocessing as mp
from pathlib import Path
import shutil
import tempfile
import threading
import time

import numpy as np

from project_dense_cpu import latency
from project_dense_tiny import datasets, graph, insert, lab, mixed, opening, require, sha, vectors, workload

NS = 1_000_000


def probe(pid, pipe, stop):
    # Darwin PROC_PIDTASKINFO. Six uint64 fields followed by twelve int32.
    # Run outside both the load generator's GIL and the server's Go scheduler.
    buf = (ctypes.c_uint64 * 12)()
    counters = (ctypes.c_int32 * 12).from_buffer(buf, 48)
    samples = []
    while not stop.is_set():
        target = time.monotonic_ns() + 2 * NS
        time.sleep(.002)
        now = time.monotonic_ns()
        require(lab.libproc.proc_pidinfo(pid, 4, 0, ctypes.byref(buf), 96) == 96, "task info")
        samples.append((now, now-target, buf[1], counters[1], counters[2], counters[8]))
        if len(samples) == 1:
            pipe.send(True)
    pipe.send(samples)


def distribution(values):
    return dict(**latency(values), count=len(values), max_ms=round(max(values), 4),
                ge10=sum(x >= 10 for x in values), ge50=sum(x >= 50 for x in values))


def summary(trace, samples, origin, offsets, writes):
    disk, groups = [], []
    for line in trace.decode().splitlines():
        _, event, start, a, b = line.split()
        row = (int(start), int(a), int(b))
        if event == "disk":
            disk.append(row)
        elif event == "group":
            groups.append(row)
    require(len(writes) == len(disk) == len(groups) and all(g[2] == 1 for g in groups),
            "expected one group per write")
    stamps, late, rss, faults, pages, switches = np.array(samples).T
    # Excess delay only, excluding the intended 2 ms sleep.
    gaps = [(int(end-d), int(end)) for end, d in zip(stamps, late) if d >= 5*NS]
    details = []
    for i, ((due, sent, got), (start, buf, sync), (flush, queued, _)) in enumerate(zip(writes, disk, groups)):
        start -= offsets[i]
        flush -= offsets[i]
        require(sent-NS <= flush <= start and start+buf+sync <= got+NS, "clock mismatch")
        if max(got-sent, sync, queued, sent-due) < 10*NS:
            continue
        lo = max(0, stamps.searchsorted(sent)-1)
        hi = min(len(stamps)-1, stamps.searchsorted(got))
        def overlap(a, b):
            return sum(max(0, min(b, y)-max(a, x)) for x, y in gaps)
        details.append(dict(index=i, at_ms=sent-origin, late_ms=sent-due, request_ms=got-sent,
                            queue_ms=queued, buffer_ms=buf, sync_ms=sync,
                            wake_request_ms=overlap(sent, got), wake_sync_ms=overlap(start+buf, start+buf+sync),
                            switches=int(switches[hi]-switches[lo]), pageins=int(pages[hi]-pages[lo])))
    worst = sorted(details, key=lambda x: -x["request_ms"])[:12]
    return dict(peak=int(max(rss)), samples=len(stamps), gap_ms=round(int(max(np.diff(stamps)))/NS, 4),
                wake=distribution((late/NS).tolist()), faults=int(faults[-1]-faults[0]),
                pageins=int(pages[-1]-pages[0]), switches=int(switches[-1]-switches[0]),
                queue=distribution([g[1]/NS for g in groups]),
                buffer=distribution([b/NS for _, b, _ in disk]),
                sync=distribution([d/NS for _, _, d in disk]),
                write=distribution([(c-b)/NS for _, b, c in writes]),
                response=distribution([(c-a)/NS for a, _, c in writes]),
                client_lag=distribution([(b-a)/NS for a, b, _ in writes]),
                slow_with_slow_sync=sum(x["request_ms"] >= 10*NS and x["sync_ms"] >= 10*NS for x in details),
                slow_with_wake=sum(x["request_ms"] >= 10*NS and x["wake_request_ms"] > 0 for x in details),
                sync_with_wake=sum(x["sync_ms"] >= 10*NS and x["wake_sync_ms"] > 0 for x in details),
                worst=[{k: round(v/NS, 4) if k.endswith("_ms") else v for k,v in x.items()} for x in worst])


def run(server, q, truth, changes, count):
    rx, tx = mp.Pipe(False)
    stop = mp.Event()
    sampler = mp.Process(target=probe, args=(server.pid, tx, stop), daemon=True)
    sampler.start()
    tx.close()
    require(rx.poll(20) and rx.recv(), "OS probe failed")
    barrier = threading.Barrier(4, timeout=10)
    queries = q[1:].tolist()
    offsets = []

    def worker(i):
        spans, hits = [], 0
        barrier.wait()
        for k in range(count):
            due = origin + k*12*NS
            left = due - time.monotonic_ns()
            if left > 0:
                time.sleep(left / 1e9)
            sent = time.monotonic_ns()
            if i == 2:
                offsets.append(anchor())
                insert(server, lab.ACTIVE, [changes[k % len(changes)]])
            else:
                j = (2*k+i) % len(truth)
                rows = server.post("search", collection=lab.ACTIVE, vector=queries[j], k=5)["results"]
                ids = {x["id"] for x in rows}
                require(len(ids) == len(rows) == 5, "invalid top five")
                hits += len(ids & truth[j])
            spans.append((due, sent, time.monotonic_ns()))
        return spans, hits

    def anchor():
        # A descheduled clock read is not a valid timebase. Retry only the
        # clock pair, retaining all elapsed time in the original HTTP span.
        for _ in range(5):
            start = time.monotonic_ns()
            wall = time.time_ns()
            end = time.monotonic_ns()
            if end-start < NS:
                return wall - (start+end)//2
        raise RuntimeError("uncertain clock anchor")

    try:
        lab.request(server.prof, "/debug/levtrace")
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            jobs = [pool.submit(worker, i) for i in range(3)]
            initial = lab.usage(server.pid)
            offset = anchor()
            origin = time.monotonic_ns()
            barrier.wait()
            a, b, w = [job.result() for job in jobs]
            elapsed = time.monotonic_ns()-origin
            drift = anchor()-offset
            final = lab.usage(server.pid)
    finally:
        stop.set()
        require(rx.poll(20), "missing samples")
        samples = rx.recv()
        sampler.join(10)
        require(sampler.exitcode == 0, "probe failed")
    result = summary(lab.request(server.prof, "/debug/levtrace")[0], samples, origin, offsets, w[0])
    result.update(ms=round(elapsed/NS, 3), cpu_ms=round((final["cpu_s"]-initial["cpu_s"])*1000, 3),
                  read=distribution([(c-b)/NS for _, b, c in a[0]+b[0]]),
                  hits=a[1]+b[1], expected=10*count, drift_ns=drift)
    require(result["hits"] == result["expected"], "recall regression")
    return result


def transition(s, q, truth, changes, *, paced_only=False):
    """Check that the fast path still pairs competitors, then returns to solo."""
    windows = []
    for paced in ([True] if paced_only else [False, True]):
        for writers in (1, 2, 1):
            lab.request(s.prof, "/debug/levtrace")
            batch = changes[4:] + changes[:4] if paced_only and writers == 2 else changes
            stats = mixed(s, q, truth, batch, writers, paced)
            trace = lab.request(s.prof, "/debug/levtrace")[0].decode()
            groups = [line.split() for line in trace.splitlines() if line.startswith("trace group ")]
            require(stats["hits"] == 640 and sum(int(g[-1]) for g in groups) == 64, "transition")
            syncs = [int(line.split()[-1])/NS for line in trace.splitlines() if line.startswith("trace disk ")]
            require(len(syncs) == len(groups), "missing sync trace")
            if paced_only:
                for change in batch[-4:]:
                    rows = s.post("search", collection=lab.ACTIVE, vector=change["vector"], k=5)["results"]
                    require(rows[0]["id"] == change["id"], "missing replacement")
            windows.append(dict(sync=distribution(syncs), paced=paced, writers=writers, groups=len(groups),
                                queue=distribution([int(g[-2])/NS for g in groups]), **stats))
    return dict(windows=windows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("binary", "fixture", "collections", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--count", type=int, default=12544)
    parser.add_argument("--transition", action="store_true")
    parser.add_argument("--paced-pg", type=Path, metavar="PGBIN", help="paced 1/2/1 control on PostgreSQL")
    args = parser.parse_args()
    if args.paced_pg:
        lab.pgbin = args.paced_pg.resolve(strict=True)
        args.transition = True
    if args.transition:
        args.count = (3 if args.paced_pg else 6) * 64
    require(args.count >= 64 and args.count % 64 == 0 and not args.output.exists(), "count or output")
    _, _, x = next(datasets(args.collections.resolve(strict=True), None))
    base, q, truth, changes = workload(x, 128)
    binary = args.binary.resolve(strict=True)
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-solo-") as tmp:
        work = Path(tmp)/"copy"
        shutil.copytree(args.fixture, work)
        snapshot = graph(work, lab.ACTIVE)
        wal = snapshot.with_name("meta.bin.wal")
        meta = dict(binary=sha(binary), snapshot=sha(snapshot), wal=sha(wal))
        db = lab.postgres(work, binary, dim=256) if args.paced_pg else contextlib.nullcontext()
        ttl = "1s" if args.paced_pg else "30s"
        with db as dsn, lab.serve(binary, work, ttl, dsn, dim=256) as server:
            if args.paced_pg:
                opening(server, q[0])
            else:
                server.post("search", collection=lab.ACTIVE, vector=q[0].tolist(), k=5)
            row = (transition(server, q, truth, changes, paced_only=bool(args.paced_pg)) if args.transition else
                   run(server, q, truth, changes, args.count))
        live, n = vectors(wal, 256)
        require(n == len(base)+args.count and len(live) == len(base), "wrong WAL count")
        for change in changes[-4:]:
            v = np.array(change["vector"])
            require(any(np.allclose(v/np.linalg.norm(v), a) for a in live), "missing last value")
        with args.output.open("x") as f:
            json.dump(dict(**meta, **row), f, indent=2)
            f.write("\n")
        print(args.output.name, [w["groups"] for w in row["windows"]] if args.transition else row["write"], flush=True)
