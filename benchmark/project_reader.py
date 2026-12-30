#!/usr/bin/env python3
"""Compare V3 readers on copies of one published graph per size (macOS)."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil
import tempfile

import project_idle as lab
from project_pressure import fixture, graph, read, require, vec, wait_eviction
from project_stream import measure


def sha(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def trial(binary, root, dim, fresh):
    path = graph(root, "large")
    wal = path.with_name("meta.bin.wal")
    wal_sha = sha(wal)
    old = path.stat()
    results = []
    with lab.serve(binary, root, "1s", dim=dim) as s:
        def search():
            hits = s.post("search", collection="large", vector=vec(0, dim), k=5)["results"]
            require(len(hits) == 5 and hits[0]["metadata"] == {"project": "large", "n": 0}, hits)
            results.append([r["id"] for r in hits])

        initial = measure(s, lambda: read(s, "large", dim)) if fresh else measure(s, search)
        wait_eviction(s, deadline=60)
        require("idle eviction: native=1" in (root / "log").read_text(), "no eviction")
        published = path.stat()
        require((old.st_ino != published.st_ino) == fresh, "unexpected graph replacement")
        reopen = measure(s, search)
        require(path.stat().st_ino == published.st_ino and "failed to publish" not in (root / "log").read_text(),
                "unexpected fallback")
        require(results[0] == results[-1], "reopen changed top five")
    for window in (initial, reopen):
        require(window["samples"] > 10 and window["gap_ms"] < 100, window)
    with path.open("rb") as f:
        header = f.read(2048)
    require(f'"wal_prefix_bytes":{wal.stat().st_size},'.encode() in header and wal_sha.encode() in header,
            "not a full snapshot")
    require(wal_sha == sha(wal), "WAL changed")
    return dict(wal_sha=wal_sha, snapshot_sha=sha(path), snapshot=published.st_size,
                wal=wal.stat().st_size, top5=results[-1], initial=initial, reopen=reopen)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "output"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 2 * 2**30, "output or space")
    hashes = {k: sha(path) for k, path in binaries.items()}
    rows = []
    for n, dim in ((8192, 256), (16384, 256), (65536, 32)):
        with tempfile.TemporaryDirectory(prefix="lev-reader-", dir="/tmp") as tmp:
            source = Path(tmp) / "source"
            fixture(binaries["before"], source, n, dim)
            ready = Path(tmp) / "ready"
            for i in range(4):
                for mode in (["before", "after"] if i % 2 == 0 else ["after", "before"]):
                    with tempfile.TemporaryDirectory(dir=tmp) as folder:
                        work = Path(folder) / "copy"
                        shutil.copytree(source if i == 0 else ready, work)
                        row = trial(binaries[mode], work, dim, i == 0)
                        if i == 0 and mode == "before":
                            shutil.copytree(work, ready)
                            reference = row
                        require(reference["wal_sha"] == row["wal_sha"], "WAL drift")
                        if i:
                            for key in ("snapshot_sha", "top5"):
                                require(reference[key] == row[key], key)
                        rows.append(dict(mode=mode, n=n, dim=dim, pair=i, **row))
                        print(n, mode, i, row["reopen"], flush=True)
    with args.output.open("x") as f:
        json.dump(dict(sha256=hashes, rows=rows), f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    main()
