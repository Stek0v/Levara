#!/usr/bin/env python3
"""Measure dense HTTP top-5 and same-project contention on private macOS fixtures."""
import argparse
import concurrent.futures as cf
import contextlib
import hashlib
import json
from pathlib import Path
import shutil
import tempfile
import threading

import numpy as np

import project_idle as lab
from project_pressure import coverage, graph, insert, record, require, vec, wait_eviction
from project_reader import sha
from project_stream import measure


def arc(n, queries=False):
    # Ordered samples on a noisy circle in a dense 256-dimensional plane.
    rng = np.random.default_rng(42)
    u, v = np.linalg.qr(rng.normal(size=(256, 2)))[0].T
    t = np.arange(n)[:, None] * (2 * np.pi / n)
    if queries:
        rng = np.random.default_rng(2026)
        t += np.pi / n
    x = np.cos(t) * u + np.sin(t) * v + rng.normal(0, .006, (n, 256))
    return np.rint(10000 * x).astype(int)


def seed(binary, root, n, ordered=False, shuffle=None):
    ids = np.arange(256, n)
    if shuffle is not None:
        np.random.default_rng(shuffle).shuffle(ids)
    x = arc(n) if ordered else None
    lab.seed(binary, root, 0)
    with lab.serve(binary, root, "2s") as s:
        for i in range(256, n, 256):
            batch = ids[i - 256:i].tolist()
            rows = [record(j, 256) for j in batch]
            if ordered:
                for row, vector in zip(rows, x[batch]):
                    row["vector"] = vector.tolist()
            insert(s, lab.ACTIVE, rows)
        wait_eviction(s, deadline=240)
    path = graph(root, lab.ACTIVE)
    require(coverage(path) == path.with_name("meta.bin.wal").stat().st_size, "incomplete snapshot")


def workload(n, scale=False, ordered=False):
    # Independent cosine oracle, outside both timing windows. Keep queries
    # fixed and choose inserts that cannot change any of their top fives.
    x = np.empty((n, 256), dtype=np.float64)
    x[:256] = np.eye(256)
    if ordered:
        x[256:] = arc(n)[256:]
    else:
        for i in range(256, n):
            x[i] = vec(i, 256)
    x /= np.linalg.norm(x, axis=1)[:, None]
    queries = arc(256, True).tolist() if ordered else [vec(999999 + i, 256) for i in range(256)]
    q = np.asarray(queries, dtype=np.float64)
    scores = q @ x.T
    nearest = np.argpartition(scores, -5, axis=1)[:, -5:]
    cutoff = np.take_along_axis(scores, nearest, axis=1).min(axis=1)
    truth = [{str(i) if i >= 256 else f"marker0row{i}" for i in row} for row in nearest]
    count = 128 if scale else 64
    writes = []
    for i in range(n, n + 512):
        row = record(i, 256)
        v = np.asarray(row["vector"], dtype=np.float64)
        if np.all(q @ (v / np.linalg.norm(v)) < cutoff - 1e-4):
            writes.append(row)
        if len(writes) == count:
            break
    require(len(writes) == count, "insufficient stable inserts")
    return queries, truth, writes


def latency(samples):
    ordered = sorted(samples)
    return {f"p{p}_ms": round(ordered[(len(ordered) - 1) * p // 100], 4) for p in (50, 95, 99)}


def trial(s, data, *, opened=False):
    queries, truth, writes = data

    def query(v, scores=None, index=None):
        rows = s.post("search", collection=lab.ACTIVE, vector=v, k=5)["results"]
        if scores is not None:
            scores[index] = [r["score"] for r in rows]
        ids = [r["id"] for r in rows]
        require(len(ids) == len(set(ids)) == 5, "invalid response")
        return ids

    def phase(mixed, offset=0):
        barrier = threading.Barrier(3, timeout=30)
        answers = [None] * len(queries)
        scores = [None] * len(queries) if opened else None
        reads, puts = [], []
        spans = []

        def worker(indices, writing=False):
            if mixed:
                barrier.wait()
            start = lab.clock()
            for i in indices:
                t = lab.clock()
                if writing:
                    insert(s, lab.ACTIVE, [writes[i]])
                    puts.append(1000 * (lab.clock() - t))
                else:
                    answers[i] = query(queries[i], scores, i)
                    reads.append(1000 * (lab.clock() - t))
            spans.append((start, lab.clock()))

        def run():
            if not mixed:
                worker(range(len(queries)))
                return
            with cf.ThreadPoolExecutor(3) as pool:
                tasks = [pool.submit(worker, range(i, len(queries), 2)) for i in (0, 1)]
                tasks.append(pool.submit(worker, range(offset, offset + 64), True))
                for task in tasks:
                    task.result()

        stats = measure(s, run)
        overlap = min(end for _, end in spans) - max(start for start, _ in spans)
        require(overlap > 0 and stats["samples"] > 10 and stats["gap_ms"] < 100, stats)
        hits = sum(len(set(ids) & expected) for ids, expected in zip(answers, truth))
        stats.update(hits=hits, reads=len(reads), writes=len(puts), read=latency(reads),
                     ranked_sha=hashlib.sha256(json.dumps(answers).encode()).hexdigest())
        if opened:
            stats["ranking"] = [list(zip(v, ids)) for v, ids in zip(scores, answers)]
        if mixed:
            stats.update(write=latency(puts), overlap_ms=round(overlap * 1000, 3))
        return stats

    scale = len(writes) == 128
    if not opened:
        path = graph(s.work, lab.ACTIVE)
        inode = path.stat().st_ino
        require(lab.inspect_server(s)["wals"] == 0, "unexpected open")
        query(vec(444444, len(queries[0])) if scale else queries[0])
        require(lab.inspect_server(s)["wals"] == 1 and path.stat().st_ino == inode, "snapshot replaced")
    if scale:
        result = dict(fresh=phase(True), repeat=phase(True, 64))
    else:
        result = dict(serial=phase(False), mixed=phase(True))
    require(all(query(w["vector"])[0] == w["id"] for w in writes), "write missing")
    return dict(**result, verified=len(writes))


def compare(root, binaries, fixtures, scale=False, ordered=False, engines=("sqlite", "pg"), pairs=3):
    rows = []
    for n, source in fixtures.items():
        path = graph(source, lab.ACTIVE)
        wal = path.with_name("meta.bin.wal")
        require(coverage(path) == wal.stat().st_size, "incomplete fixture")
        meta = dict(n=n, wal_sha=sha(wal), snapshot_sha=sha(path))
        if scale:
            meta["layout"] = "arc" if ordered else "random"
        data = workload(n, scale, ordered)
        for engine in engines:
            for pair in range(pairs):
                order = ("before", "after") if (pair + int(engine == "pg")) % 2 == 0 else ("after", "before")
                for mode in order:
                    binary = binaries[mode]
                    with tempfile.TemporaryDirectory(dir=root) as tmp:
                        work = Path(tmp) / "copy"
                        shutil.copytree(source, work)
                        with (lab.postgres(work, binary) if engine == "pg" else contextlib.nullcontext()) as dsn:
                            with lab.serve(binary, work, "5m", dsn) as s:
                                result = trial(s, data)
                    rows.append(dict(**meta, engine=engine, pair=pair + 1, mode=mode, **result))
                    stats = result["fresh" if scale else "mixed"]
                    print(n, engine, pair + 1, mode, stats["hits"], stats["cpu_ms"], flush=True)
                for key in (("fresh", "repeat") if scale else ("serial", "mixed")):
                    require(rows[-1][key]["ranked_sha"] == rows[-2][key]["ranked_sha"], "ranking drift")
    return dict(sha256={k: sha(v) for k, v in binaries.items()}, rows=rows)


def compare_groups(root, binaries, sources=None):
    rows = []
    ranks = {}
    for n, ordered, shuffle in [(8192, True, 17), (65536, True, 17), (65536, True, 93),
                                 (65536, True, None), (65536, False, None)]:
        key = (n, ordered, shuffle)
        if sources is None:
            source = root / f"{n}-{ordered}-{shuffle}"
            seed(binaries["before"], source, n, ordered, shuffle)
        else:
            source = sources[key]
        batch = compare(root, binaries, {n: source}, True, ordered)
        for row in batch["rows"]:
            row["shuffle"] = shuffle
            for phase in ("fresh", "repeat"):
                digest = row[phase]["ranked_sha"]
                require(ranks.setdefault((n, ordered), digest) == digest, "order-dependent ranking")
            rows.append(row)
    return dict(sha256=batch["sha256"], rows=rows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "output"):
        parser.add_argument(key, type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--groups", action="store_true", help="compare the same IDs in multiple insertion orders")
    mode.add_argument("--scale", action="store_true", help="compare fresh and repeated concurrent reads")
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    lab.pgbin = args.pgbin.resolve(strict=True)
    require((lab.pgbin / "pg_ctl").is_file() and not args.output.exists(), "pgbin or output")
    require(shutil.disk_usage("/tmp").free > 3 * 2**30, "disk reserve")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="dense-cpu-") as tmp:
        root = Path(tmp)
        if args.groups:
            result = compare_groups(root, binaries)
        else:
            fixtures = {n: root / str(n) for n in (32769, 65536)}
            for n, source in fixtures.items():
                seed(binaries["before"], source, n)
            result = compare(root, binaries, fixtures, args.scale)
            if args.scale:
                ordered = {n: root / f"arc-{n}" for n in (8192, 65536)}
                for n, source in ordered.items():
                    seed(binaries["before"], source, n, ordered=True)
                result["rows"].extend(compare(root, binaries, ordered, True, True)["rows"])
        with args.output.open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
