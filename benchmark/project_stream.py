#!/usr/bin/env python3
"""Sample variant A process RSS and CPU on private macOS fixtures."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil
import tempfile
import threading

import project_idle as lab
from project_pressure import fixture, graph, read, require, wait_eviction


def measure(s, action):
    stop = threading.Event()
    start = lab.usage(s.pid)
    samples = []

    def sample():
        while not stop.wait(.001):
            samples.append((lab.clock(), lab.usage(s.pid)["rss"]))

    sampler = threading.Thread(target=sample)
    sampler.start()
    t = lab.clock()
    try:
        action()
        end = lab.usage(s.pid)
        finish = lab.clock()
    finally:
        stop.set()
        sampler.join()
    points = [(t, start["rss"]), *samples, (finish, end["rss"])]
    gap = max(b[0]-a[0] for a, b in zip(points, points[1:]))
    return dict(ms=round(1000*(finish-t), 3), cpu_ms=round(1000*(end["cpu_s"]-start["cpu_s"]), 3),
                rss=start["rss"], peak=max(p[1] for p in points), samples=len(points),
                gap_ms=round(1000*gap, 3))


def trial(binaries, mode, root, n, dim, missing, check_old):
    path = graph(root, "large")
    wal = path.with_name("meta.bin.wal")
    size = wal.stat().st_size
    sha = hashlib.sha256(wal.read_bytes()).hexdigest()
    if missing:
        path.unlink()
    with lab.serve(binaries[mode], root, "1s", dim=dim) as s:
        def search():
            read(s, "large", dim)

        initial = measure(s, search)
        idle = measure(s, lambda: wait_eviction(s, deadline=60))
        require("idle eviction: native=1" in (root / "log").read_text(), "no eviction")
        snapshot = json.loads(path.read_bytes())
        covered = missing or mode == "after" or (size <= 16 << 20 and n <= 32768)
        require(snapshot["wal_prefix_bytes"] == (size if covered else 0), "unexpected prefix")
        if covered:
            require(snapshot["wal_prefix_sha256"] == sha and len(snapshot["nodes"]) == n, "bad snapshot")
        inode = path.stat().st_ino
        reopen = measure(s, search)
        require(path.stat().st_ino == inode and "failed to publish" not in (root / "log").read_text(),
                "unexpected rebuild")
    if check_old:
        with lab.serve(binaries["before"], root, dim=dim) as s:
            read(s, "large", dim)
            require(path.stat().st_ino == inode and "failed to publish" not in (root / "log").read_text(),
                    "old reader rejected snapshot")
    require(hashlib.sha256(wal.read_bytes()).hexdigest() == sha, "WAL changed")
    return dict(mode=mode, n=n, dim=dim, missing=missing, wal=size, sha=sha,
                prefix=snapshot["wal_prefix_bytes"], snapshot=path.stat().st_size, old_reader=check_old,
                initial=initial, idle=idle, reopen=reopen)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "output"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 2 * 2**30, "output or space")
    hashes = {k: hashlib.sha256(path.read_bytes()).hexdigest() for k, path in binaries.items()}
    rows = []
    for n, dim in ((8192, 256), (16384, 256), (65536, 32)):
        with tempfile.TemporaryDirectory(prefix="lev-stream-", dir="/tmp") as tmp:
            source = Path(tmp) / "source"
            fixture(binaries["before"], source, n, dim)
            for i in range(4):
                for mode in (["before", "after"] if i % 2 == 0 else ["after", "before"]):
                    with tempfile.TemporaryDirectory(dir=tmp) as folder:
                        work = Path(folder) / "copy"
                        shutil.copytree(source, work)
                        row = trial(binaries, mode, work, n, dim, i == 3, i == 0 and mode == "after")
                        rows.append(row)
                        print(n, mode, i, row["idle"]["cpu_ms"], row["reopen"]["ms"], flush=True)
    with args.output.open("x") as f:
        json.dump(dict(sha256=hashes, rows=rows), f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    main()
