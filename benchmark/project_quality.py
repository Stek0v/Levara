#!/usr/bin/env python3
"""Paired HNSW builds and top-five recall on the same isolated mixed WAL (macOS)."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile

import project_idle as lab
from project_pressure import graph, insert, record, require
from project_reader import sha
from project_stream import measure


def trial(binary, wal, seed, order):
    env = dict(os.environ, GOMAXPROCS="2", BUILD_WAL=str(wal), BUILD_DIM="256",
               BUILD_SEED=str(seed), BUILD_QUALITY="1", BUILD_ORDER=order)
    with subprocess.Popen([binary, "-test.run=^TestBuildProbe$", "-test.timeout=180s"], env=env,
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as p:
        def line(tag):
            parts = p.stdout.readline().split()
            require(parts and parts[0] == tag, (tag, parts))
            return parts[1:]

        def resume():
            p.stdin.write("b")
            p.stdin.flush()

        def window(tag):
            timing = []

            def run():
                resume()
                timing.extend(line(tag))

            stats = measure(p, run)
            require(stats["samples"] > 2 and stats["gap_ms"] < 100, stats)
            return float(timing[0]), stats

        try:
            line("ready")
            ms, build = window("built")
            resume()
            digest, cycle, links, upper, count = line("graph")
            groups = {}
            for _ in range(4):
                kind, = line("ready")
                us, search = window("done")
                resume()
                top, hits, mrr = line("hits")
                groups[kind] = dict(top1=int(top), hits5=int(hits), mrr10=float(mrr), batch_us=us, search=search)
            require(p.wait(timeout=10) == 0, "probe failed")
            return dict(count=int(count), seed=seed, order=order, graph_sha=digest, cycle=int(cycle),
                        links=int(links), upper=int(upper), build_ms=ms, build=build, groups=groups)
        finally:
            if p.poll() is None:
                p.kill()


def run(args, source, n):
    lab.seed(args.server, source, 0)
    with lab.serve(args.server, source, "5m") as s:
        for i in range(256, n, 256):
            insert(s, lab.ACTIVE, [record(j, 256) for j in range(i, min(n, i + 256))])
    wal = graph(source, lab.ACTIVE).with_name("meta.bin.wal")
    result = dict(wal_sha=sha(wal), queries=256, k=5, n=n, dim=256, rows=[],
                  sha256={k: sha(getattr(args, k)) for k in ("before", "after", "server")})
    seeds = [7, 43, 101, 7]
    if args.scale:
        seeds = [7, 43, 101] if n == 16384 else [7]
    start_after = n in (32768, 65536)
    for i, seed in enumerate(seeds):
        order = "reverse" if i == 3 else "forward"
        pair = {}
        for mode in (("after", "before") if (i % 2 == 1) != start_after else ("before", "after")):
            row = trial(getattr(args, mode), wal, seed, order)
            require(row["count"] == n, (row["count"], n))
            result["rows"].append(dict(mode=mode, **row))
            pair[mode] = row["graph_sha"]
            print(n, mode, seed, order, row["build_ms"], {k: v["hits5"] for k, v in row["groups"].items()}, flush=True)
        require(pair["before"] == pair["after"] and sha(wal) == result["wal_sha"], "graph or WAL drift")
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("server", "before", "after", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--scale", action="store_true", help="compare both sides of the former eight-page limit")
    args = parser.parse_args()
    require(not args.output.exists(), "output exists")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="quality-") as tmp:
        if args.scale:
            result = [run(args, Path(tmp) / str(n), n) for n in (16384, 32768, 32769, 65536)]
        else:
            result = run(args, Path(tmp) / "mixed", 16384)
        with args.output.open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
