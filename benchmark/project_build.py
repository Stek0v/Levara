#!/usr/bin/env python3
"""Measure isolated graph builds and real first requests on temporary macOS fixtures."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

import project_idle as lab
import project_reader
import project_stream
from project_pressure import fixture, graph, insert, record, require
from project_reader import sha


def probe(binary, wal, dim, n, seed):
    env = dict(os.environ, GOMAXPROCS="2", BUILD_WAL=str(wal), BUILD_DIM=str(dim), BUILD_SEED=str(seed))
    with subprocess.Popen([binary, "-test.run=^TestBuildProbe$", "-test.timeout=180s"], env=env,
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as p:
        try:
            require(p.stdout.readline().strip() == "ready", "probe setup")
            timing = []

            def build():
                p.stdin.write("b")
                p.stdin.flush()
                timing.extend(p.stdout.readline().split())

            window = project_stream.measure(p, build)
            require(timing and timing[0] == "built" and window["samples"] > 10, timing)
            out, _ = p.communicate("q", timeout=90)
            require(p.returncode == 0, out)
            tag, count, entry, level, digest, hits = out.splitlines()[0].split()
            require(tag == "result" and int(count) == n, out)
            return dict(build_ms=float(timing[1]), window=window, entry=entry, level=int(level),
                        graph_sha=digest, self_hits=int(hits))
        finally:
            if p.poll() is None:
                p.kill()


def run(root, servers, probes):
    rows = []
    for n, dim, mixed in [(8192, 256, False), (16384, 256, False), (65536, 32, False), (16384, 256, True)]:
        source = root / ("mixed" if mixed else str(n))
        if mixed:
            lab.seed(servers["before"], source, 0)
            with lab.serve(servers["before"], source, "5m") as s:
                for i in range(256, n, 256):
                    insert(s, lab.ACTIVE, [record(j, dim) for j in range(i, i + 256)])
        else:
            fixture(servers["before"], source, n, dim)
        wal = graph(source, lab.ACTIVE if mixed else "large").with_name("meta.bin.wal")
        digest = sha(wal)
        for i, seed in enumerate((7, 43, 101)):
            common = dict(n=n, dim=dim, mixed=mixed, seed=seed, wal_sha=digest)
            modes = ("before", "after") if i % 2 == 0 else ("after", "before")
            pair = {}
            for mode in modes:
                stats = probe(probes[mode], wal, dim, n, seed)
                rows.append(dict(kind="graph", mode=mode, **common, **stats))
                pair[mode] = [stats[k] for k in ("graph_sha", "entry", "level", "self_hits")]
                print(n, mixed, seed, mode, stats["build_ms"], stats["self_hits"], flush=True)
            require(pair["before"] == pair["after"], pair)
            if mixed:
                continue
            for missing in ([False, True] if i == 0 else [False]):
                for mode in modes:
                    with tempfile.TemporaryDirectory(dir=root) as tmp:
                        work = Path(tmp) / "copy"
                        shutil.copytree(source, work)
                        if missing:
                            stats = project_stream.trial(servers, mode, work, n, dim, True, False)
                        else:
                            stats = project_reader.trial(servers[mode], work, dim, True)
                        require(stats.get("wal_sha", stats.get("sha")) == digest, "WAL drift")
                        rows.append(dict(kind="missing" if missing else "empty", mode=mode, n=n, dim=dim,
                                         pair=i+1, wal_sha=digest, initial=stats["initial"], reopen=stats["reopen"]))
                        print(n, mode, rows[-1]["kind"], stats["initial"], flush=True)
    return rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "before_probe", "after_probe", "output"):
        parser.add_argument(key, type=Path)
    args = parser.parse_args()
    servers = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    probes = {k: getattr(args, k+"_probe").resolve(strict=True) for k in servers}
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 2 * 2**30, "output or space")
    hashes = {k: sha(v) for k, v in vars(args).items() if k != "output"}
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="build-probe-") as tmp:
        rows = run(Path(tmp), servers, probes)
        with args.output.open("x") as f:
            json.dump(dict(sha256=hashes, rows=rows), f, indent=2)
            f.write("\n")
