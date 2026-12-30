#!/usr/bin/env python3
"""Paired macOS measurements with a fixed live set and competing WAL writers."""
import argparse
import concurrent.futures as cf
import contextlib
import json
from pathlib import Path
import shutil
import tempfile
import threading
import time

import numpy as np

import project_idle as lab
from project_dense_cpu import latency
from project_dense_real import datasets, opening, record, seed, split, vectors
from project_pressure import coverage, graph, insert, require
from project_reader import sha
from project_stream import measure


def workload(x, n, slots=4):
    base, probes, _, _ = split(x)
    # Reserve mutable IDs below every top five. Alternate two disjoint sets of
    # replacement vectors so neither visibility nor writer order changes truth.
    base = base[:n-slots]

    def unit(a):
        return a / np.linalg.norm(a.astype(np.float64), axis=1)[:, None]

    q = unit(probes)
    scores = q @ unit(base).T
    nearest = np.argsort(-scores, axis=1, kind="stable")[:, :5]
    truth = [{str(i) for i in row} for row in nearest[1:]]
    cutoff = np.take_along_axis(scores, nearest[:, -1:], axis=1)
    safe = np.all(q @ unit(x).T < cutoff - 1e-4, axis=0)
    _, idx, counts = np.unique(x, axis=0, return_index=True, return_counts=True)
    used = {v.tobytes() for v in base}
    pool = [x[i] for i in idx[counts == 1] if safe[i] and x[i].tobytes() not in used]
    require(len(pool) >= 3*slots, "insufficient stable replacements")
    writes = [record(n-slots+i%slots, pool[slots+i%(2*slots)]) for i in range(64)]
    return np.vstack([base, pool[:slots]]), probes, truth, writes


def mixed(s, probes, truth, writes, writers, paced):
    require(writers > 0 or not paced, "paced reads require writer cadence")
    barrier = threading.Barrier(2 + writers, timeout=30)
    answers = [None] * len(truth)
    queries = probes[1:].tolist()

    def worker(i):
        writing = i >= 2
        indices = range(i-2, len(writes), writers) if writing else range(i, len(queries), 2)
        times = []
        barrier.wait()
        start = lab.clock()
        # Equal target cadence across builds. Count any start delay in
        # response time so a stalled client cannot hide a missed deadline.
        for k, j in enumerate(indices):
            if paced:
                t = start + k * (.012 if writing else .012 / writers)
                delay = t - lab.clock()
                if delay > 0:
                    time.sleep(delay)
            else:
                t = lab.clock()
            if writing:
                insert(s, lab.ACTIVE, [writes[j]])
            else:
                rows = s.post("search", collection=lab.ACTIVE, vector=queries[j], k=5)["results"]
                answers[j] = [row["id"] for row in rows]
            times.append(1000 * (lab.clock() - t))
        return start, lab.clock(), times

    with cf.ThreadPoolExecutor(2 + writers) as pool:
        spans = []
        stats = measure(s, lambda: spans.extend(pool.map(worker, range(2 + writers))))
    overlap = min(b for _, b, _ in spans) - max(a for a, _, _ in spans)
    require(overlap > 0 and stats["samples"] > 10, "missing overlap or samples")
    require(all(len(ids) == len(set(ids)) == 5 for ids in answers), "invalid results")
    reads = [t for _, _, times in spans[:2] for t in times]
    puts = [t for _, _, times in spans[2:] for t in times]
    hits = sum(len(set(ids) & expected) for ids, expected in zip(answers, truth))
    return dict(**stats, hits=hits, reads=len(reads), writes=len(puts), read=latency(reads),
                write=latency(puts) if puts else None, overlap_ms=round(1000 * overlap, 3))


def compare(root, binaries, x, n, pairs, paced):
    base, probes, truth, writes = workload(x, n)
    dim = base.shape[1]
    fixture = root / f"{n}-{dim}"
    seed(binaries["before"], fixture, base)
    path = graph(fixture, lab.ACTIVE)
    wal = path.with_name("meta.bin.wal")
    meta = dict(n=n, dim=dim, snapshot_sha=sha(path), wal_sha=sha(wal), prefix=coverage(path))
    for engine in ("sqlite", "pg"):
        for pair in range(pairs):
            order = ["before", "after"]
            if (pair + int(engine == "pg")) % 2:
                order.reverse()
            for mode in order:
                binary = binaries[mode]
                with tempfile.TemporaryDirectory(dir=root) as tmp:
                    work = Path(tmp) / "copy"
                    shutil.copytree(fixture, work)
                    db = lab.postgres(work, binary, dim=dim) if engine == "pg" else contextlib.nullcontext()
                    with db as dsn, lab.serve(binary, work, "1s", dsn, dim=dim) as s:
                        stats = opening(s, probes[0])
                        # End each window on different vectors for the same IDs.
                        for writers, changes in ((1, writes), (2, writes[4:] + writes[:4])):
                            stats[f"w{writers}"] = mixed(s, probes, truth, changes, writers, paced)
                            for w in changes[-4:]:
                                rows = s.post("search", collection=lab.ACTIVE, vector=w["vector"], k=5)["results"]
                                require(rows[0]["id"] == w["id"], "missing replacement")
                    live, count = vectors(graph(work, lab.ACTIVE).with_name("meta.bin.wal"), dim)
                    require(count == n + 128 and len(live) == n, "unexpected WAL state")
                    # Final four ID positions may interleave across writers.
                    expected = np.array([w["vector"] for w in writes[:4]])
                    expected /= np.linalg.norm(expected, axis=1)[:, None]
                    require(all(any(np.allclose(v, row, atol=1e-6) for row in live[-4:])
                                for v in expected), "wrong WAL replacements")
                print(n, dim, engine, pair+1, mode, stats["reopen"]["ms"], stats["w2"]["write"]["p95_ms"], flush=True)
                yield dict(**meta, engine=engine, pair=pair+1, mode=mode, **stats)


def run(root, binaries, corpora, paced=False):
    rows = []
    for _, _, x in corpora:
        for n in ((32, 64, 128) if not paced and x.shape[1] == 256 else (128,)):
            rows.extend(compare(root, binaries, x, n, 4 if paced else 6, paced))
    return dict(paced=paced, sha256={k: sha(v) for k, v in binaries.items()}, rows=rows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "collections", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--paced", action="store_true", help="128 rows at fixed target intervals")
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    lab.pgbin = args.pgbin.resolve(strict=True)
    require((lab.pgbin / "pg_ctl").is_file() and not args.output.exists(), "pgbin or output")
    require(shutil.disk_usage("/tmp").free > 3 * 2**30, "disk reserve")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-tiny-") as tmp:
        cases = datasets(args.collections.resolve(strict=True), None)
        result = run(Path(tmp), binaries, [next(cases), next(cases)], args.paced)
        with args.output.open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
