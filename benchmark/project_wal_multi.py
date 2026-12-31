#!/usr/bin/env python3
"""Paired small WAL throughput and cross-collection impact on macOS."""
import argparse
import concurrent.futures
import contextlib
import http.client
import json
from pathlib import Path
import shutil
import tempfile
import threading
import time

import numpy as np

from project_dense_cpu import latency
from project_dense_real import record
from project_dense_tiny import datasets, graph, insert, lab, measure, mixed, require, sha, vectors, workload
from project_pressure import coverage, wait_eviction

A, B, C = lab.ACTIVE, "_memories_p1", "_memories_p2"


class Clients:
    """One HTTP connection per worker. Avoid exhausting ephemeral ports in TIME_WAIT."""
    def __init__(self, server):
        self.pid, self.prof, self.port = server.pid, server.prof, server.http
        self.local = threading.local()
        self.connections = []

    def post(self, path, **args):
        if not hasattr(self.local, "conn"):
            self.local.conn = http.client.HTTPConnection(lab.HOST, self.port, timeout=20)
            self.connections.append(self.local.conn)
        conn = self.local.conn
        conn.request("POST", "/api/v1/" + path, json.dumps(args), {"Content-Type": "application/json"})
        response = conn.getresponse()
        data = response.read()
        require(response.status == 200, (path, response.status, data[:256]))
        return json.loads(data)

    def close(self):
        for conn in self.connections:
            conn.close()


def fixture(binary, root, x):
    hot = workload(x, 128, slots=8)
    side = workload(x[::-1], 128)
    for change in side[3]:
        change["id"] = "b" + change["id"]
    root.mkdir()
    with lab.serve(binary, root, "2s", dim=x.shape[1]) as s:
        for name, prefix, rows in ((A, "", hot[0]), (B, "b", side[0]), (C, "c", hot[0])):
            insert(s, name, [record(prefix+str(i), v) for i, v in enumerate(rows)])
        wait_eviction(s, deadline=60)
    fingerprints = {}
    for name in (A, B, C):
        snapshot = graph(root, name)
        wal = snapshot.with_name("meta.bin.wal")
        require(coverage(snapshot) == wal.stat().st_size, "incomplete snapshot")
        fingerprints[name] = [sha(snapshot), sha(wal)]
    return hot, side, fingerprints


def search(s, name, q):
    out = s.post("search", collection=name, vector=q, k=5)["results"]
    ids = [row["id"] for row in out]
    require(len(ids) == len(set(ids)) == 5, "invalid top five")
    return ids


def verify_latest(s, name, changes):
    for row in changes[-(8 if name == A else 4):]:
        require(search(s, name, row["vector"])[0] == row["id"], "wrong latest ID")


def events(s):
    return [line.split() for line in lab.request(s.prof, "/debug/levtrace")[0].decode().splitlines()]


def groups(trace, name, count):
    sizes = [int(x[-1]) for x in trace if x[1:3] == ["group", name]]
    syncs = [int(x[-1])/1e6 for x in trace if x[1:3] == ["disk", name]]
    require(sum(sizes) == count and len(sizes) == len(syncs), "incomplete group trace")
    waits = [int(x[-2])/1e6 for x in trace if x[1:3] == ["group", name]]
    depth = [int(x[4]) for x in trace if x[1:3] == ["group", name] and len(x) == 7]
    require(not depth or len(depth) == len(sizes), "incomplete queue trace")
    return dict(waiters={str(n): depth.count(n) for n in sorted(set(depth)) if n >= 0},
                groups=len(sizes), largest=max(sizes), sync=latency(syncs),
                wait=latency(waits), singletons=sizes.count(1),
                slow_singletons=sum(size == 1 and wait >= 1 for size, wait in zip(sizes, waits)))


def writer_windows(s, hot, scenario):
    _, q, truth, changes = hot
    # Each reader sends 128 queries, matching the writers’ common time horizon.
    q = np.concatenate((q, q[1:]))
    truth = truth * 2
    windows = []
    writers_per_phase = [2, 4, 8]
    slots = 8
    if scenario == "thirds":
        # Six mutable IDs, alternating revisions. Both 3 and 6 divide 120.
        writers_per_phase = [3, 6]
        slots = 6
        changes = [row for i, row in enumerate(changes) if i % 8 < slots]
        changes += changes[:12]
    phases = [(paced, n) for paced in (False, True) for n in writers_per_phase]
    if scenario != "thirds":
        phases.insert(0, (False, 1))
    for paced, writers in phases:
        if scenario == "trace":
            events(s)
        # Flip the last values on every phase, with no shared ID between writers.
        changes = changes[slots:] + changes[:slots]
        stats = mixed(s, q, truth, changes*2, writers, paced)
        require(stats["hits"] == 1280, "active recall")
        if scenario == "trace":
            stats.update(groups(events(s), A, 128))
        verify_latest(s, A, changes[-slots:])
        windows.append(dict(paced=paced, writers=writers, **stats))
    return dict(windows=windows), 2*len(changes)*len(windows), 0


def sync_overlap(trace, source=A):
    # The trace stores start of buffer flush, flush duration and Sync duration.
    # Per-WAL syncs are serial. Compare their wall-clock intervals on this host.
    def intervals(name):
        for row in trace:
            if row[1:3] == ["disk", name]:
                start, flush, duration = map(int, row[3:])
                yield start + flush, start + flush + duration

    active = iter(intervals(source))
    other = next(active, None)
    overlap = []
    separate = []
    for start, end in intervals(B):
        while other and other[1] <= start:
            other = next(active, None)
        times = overlap if other and other[0] < end else separate
        times.append((end - start)/1e6)
    return [dict(count=len(t), sync=latency(t) if t else None) for t in (overlap, separate)]


def neighbors(s, hot, side, scenario, count=128, factors=False, drive=None, traced=True):
    """Fixed-rate B traffic. Add four writers on A, optionally stalling A's sync."""
    busy = scenario in ("busy", "stall")
    load = scenario if scenario in ("cpu", "disk", "both") else ""
    disk = load in ("disk", "both")
    clients = 7 if busy else 3
    q = side[1][1:].tolist()
    truth = [{"b"+key for key in ids} for ids in side[2]]
    barrier = threading.Barrier(clients+1, timeout=15)

    def worker(i):
        spans, hits = [], 0
        barrier.wait()
        for k in range(count):
            due = origin + k*.012
            wait = due - lab.clock()
            if wait > 0:
                time.sleep(wait)
            sent = lab.clock()
            wall = time.time_ns()
            if i < 2:
                j = (2*k+i) % 128
                ids = search(s, B, q[j])
                require(all(key.startswith("b") for key in ids), "leaked active ID")
                hits += len(set(ids) & truth[j])
            elif i == 2:
                insert(s, B, [side[3][k % 64]])
            else:
                insert(s, A, [hot[3][(4*k+i-3) % 64]])
            spans.append((due, sent, lab.clock(), wall, time.time_ns()))
        return spans, hits

    def execute():
        nonlocal origin
        origin = lab.clock()
        barrier.wait()
        results.extend(f.result() for f in jobs)

    if traced:
        events(s)
    results, origin = [], None
    if factors:
        lab.request(s.prof, "/debug/levload?load="+load)
    written = lab.usage(s.pid)["written"]
    with concurrent.futures.ThreadPoolExecutor(clients) as pool:
        jobs = [pool.submit(worker, i) for i in range(clients)]
        with drive or contextlib.nullcontext() as pressure:
            stats = measure(s, execute)
    if pressure is not None:
        stats["drive"] = pressure
    stats["disk_written"] = lab.usage(s.pid)["written"] - written
    if factors:
        lab.request(s.prof, "/debug/levload")
    trace = events(s) if traced else []
    if factors:
        counts = {x[2]: int(x[3]) for x in trace if x[1] == "load"}
        expected = {"cpu", "disk"} if load == "both" else {load} if load else set()
        require(set(counts) == expected and all(n > 0 for n in counts.values()), "missing pressure")
        trace = [x for x in trace if x[1] != "load"]
        scratch = [int(x[-1])/1e6 for x in trace if x[2] == "scratch"]
        require(len(scratch) == counts.get("disk", 0), "scratch sync count")
        stats["pressure"] = counts
        if disk:
            stats["scratch_sync"] = latency(scratch)
    holds = [(int(t), int(t)+int(d)) for _, _, _, t, d in (x for x in trace if x[1] == "pause")]
    require(all(x[2] in (A, B, "scratch") and (x[1] != "pause" or x[2] == A) for x in trace), "unexpected WAL")
    require(len(holds) == (16 if scenario == "stall" else 0), "missing/unexpected pause")
    spans = [rows for rows, _ in results]
    overlap = min(v[-1][2] for v in spans) - max(v[0][1] for v in spans)
    require(overlap > .95*(count-1)*.012 and sum(n for _, n in results) == 10*count, "neighbor overlap or recall")

    def metrics(clients):
        rows = [r for v in clients for r in v]
        return dict(count=len(rows), service=latency([(c-b)*1000 for _, b, c, _, _ in rows]),
                    response=latency([(c-a)*1000 for a, _, c, _, _ in rows]),
                    inside=sum(any(start <= begin <= end <= finish for start, finish in holds)
                               for _, _, _, begin, end in rows))

    stats.update(hits=10*count, overlap_ms=round(overlap*1000, 3), pauses=len(holds),
                 side_read=metrics(spans[:2]), side_write=metrics(spans[2:3]),
                 side_wal=groups(trace, B, count) if traced else None)
    if traced and (count > 128 or drive is not None):
        require(stats["side_wal"]["groups"] == count, "single writer sync count")
        stats["overlapping"], stats["separate"] = sync_overlap(trace, "scratch" if disk else A)
        require(stats["overlapping"]["count"] + stats["separate"]["count"] == count, "sync spans")
        if drive is None:
            require(bool(stats["overlapping"]["count"]) == (busy or disk), "missing or unexpected concurrent sync")
        stats["write_windows"] = [latency([(c-b)*1000 for _, b, c, _, _ in spans[2][j:j+512]])
                                  for j in range(0, count, 512)]
    if holds:
        require(stats["side_read"]["inside"] and stats["side_write"]["inside"], "neighbor made no progress")
    verify_latest(s, B, side[3])
    if busy:
        stats.update(active_write=metrics(spans[3:]), active_wal=groups(trace, A, 4*count) if traced else None)
        verify_latest(s, A, hot[3])
    else:
        require(not any(x[2] == A for x in trace), "unexpected active write")
    return stats, 4*count if busy else 0, count


def trial(binary, seed, root, engine, hot, side, scenario, shared=False, factors=False, drive=None, traced=True):
    work = root / "copy"
    shutil.copytree(seed, work)
    cold = graph(work, C).parent
    def digest():
        return {p.name: sha(p) for p in cold.iterdir() if p.is_file()}
    initial = digest()
    if shared or factors or drive is not None:
        devices = {graph(work, name).with_name("meta.bin.wal").stat().st_dev for name in (A, B)}
        require(devices == {work.stat().st_dev}, "different volumes")
    dim = hot[0].shape[1]
    db = lab.postgres(work, binary, dim=dim) if engine == "pg" else contextlib.nullcontext()
    with db as dsn, lab.serve(binary, work, "5m" if shared else "60s", dsn, dim=dim) as s:
        require(lab.inspect_server(s)["wals"] == 0, "eager WAL")
        for name, data, prefix in ((A, hot, ""), (B, side, "b")):
            ids = search(s, name, data[1][1].tolist())
            require(set(ids) == {prefix+i for i in data[2][0]}, "wrong warm project")
        require(lab.inspect_server(s)["wals"] == 2, "expected two open WALs")
        with contextlib.closing(Clients(s)) as clients:
            if scenario in ("stock", "trace", "thirds"):
                result, na, nb = writer_windows(clients, hot, scenario)
            else:
                result, na, nb = neighbors(clients, hot, side, scenario,
                                           512 if factors else 5120 if shared else 128, factors, drive, traced)
        require(lab.inspect_server(s)["wals"] == 2, "unexpected open/eviction")
    require(initial == digest(), "cold files changed")
    for name, count in ((A, na), (B, nb)):
        live, n = vectors(graph(work, name).with_name("meta.bin.wal"), dim)
        require(len(live) == 128 and n == 128 + count, "wrong final WAL")
    return dict(**result, writes_a=na, writes_b=nb, cold_unchanged=True)


def run(args):
    lab.pgbin = args.pgbin.resolve(strict=True)
    require((lab.pgbin/"pg_ctl").is_file() and args.pairs > 0 and not args.output.exists(), "arguments")
    require(shutil.disk_usage("/tmp").free > 3*2**30, "disk reserve")
    cases = datasets(args.collections.resolve(strict=True), None)
    if args.dim == 768:
        next(cases)
    x = next(cases)[2]
    require(x.shape[1] == args.dim, "wrong dimension")
    binaries = {"before": args.before.resolve(strict=True), "after": args.after.resolve(strict=True)}
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-multi-") as tmp:
        seed = Path(tmp)/"seed"
        hot, side, meta = fixture(binaries["before"], seed, x)
        rows = []
        scenarios = ["idle", "busy", "stall"] if args.scenario == "neighbor" else [args.scenario]
        if args.scenario == "shared":
            scenarios = ["idle", "busy"]
        if args.scenario == "factors":
            scenarios = ["idle", "cpu", "disk", "both", "busy"]
        hashes = {}
        for engine in args.engines:
            for i in range(args.pairs):
                order = ["before", "after"]
                if (i + int(engine == "pg")) % 2:
                    order.reverse()
                for scenario in scenarios[i%len(scenarios):] + scenarios[:i%len(scenarios)]:
                    for mode in order:
                        binary = binaries[mode]
                        if args.scenario not in ("stock", "thirds"):
                            kind = "pressure" if args.scenario == "factors" else "delayed" if scenario == "stall" else "natural"
                            binary = binary.parent / (mode+"-diag") / kind
                        hashes.setdefault(mode, {})[scenario] = sha(binary)
                        with tempfile.TemporaryDirectory(dir=tmp) as work:
                            r = trial(binary, seed, Path(work), engine, hot, side, scenario,
                                      args.scenario == "shared", args.scenario == "factors")
                        rows.append(dict(mode=mode, engine=engine, pair=i+1, scenario=scenario, **r))
                        print(args.dim, engine, scenario, i+1, mode,
                              [w.get("groups", w["write"]["p95_ms"]) for w in r.get("windows", [])],
                              r.get("pauses", ""), flush=True)
        with args.output.open("x") as f:
            json.dump(dict(dim=args.dim, sha256=hashes, fixture=meta, rows=rows), f, indent=2)
            f.write("\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before","after","pgbin","collections","output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--dim", type=int, choices=[256,768], default=256)
    parser.add_argument("--pairs", type=int, default=6)
    parser.add_argument("--engines", nargs="+", choices=["sqlite","pg"], default=["sqlite","pg"])
    parser.add_argument("--scenario", choices=["stock","trace","neighbor","shared","factors","thirds"], default="stock")
    run(parser.parse_args())
