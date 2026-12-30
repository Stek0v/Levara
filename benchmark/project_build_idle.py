#!/usr/bin/env python3
"""Thirty-minute paired idle windows for eager, prior lazy and optimized lazy servers."""
import argparse
import contextlib
import json
from pathlib import Path
import shutil
import tempfile
import time

import project_idle as lab
from project_pressure import graph, insert, read, record, require
from project_reader import sha


def run(root, binaries):
    source = root / "seed"
    lab.seed(binaries["before"], source, 100)
    large = root / "large"
    shutil.copytree(source, large)
    with lab.serve(binaries["before"], large, "5m") as s:
        for i in range(0, 16384, 256):
            insert(s, "large", [record(j, 256) for j in range(i, i + 256)])

    servers = []
    with contextlib.ExitStack() as stack:
        def add(engine, mode, i, seed):
            require(shutil.disk_usage(root).free > 5 * 2**30, "disk reserve")
            name = f"{engine}-{mode}-{i}"
            work = root / name
            shutil.copytree(seed, work)
            binary = binaries["before" if mode == "before" else "after"]
            dsn = stack.enter_context(lab.postgres(work, binary)) if engine == "pg" else None
            s = stack.enter_context(lab.serve(binary, work, None if mode == "eager" else "5m", dsn))
            path = graph(work, "large" if seed == large else lab.ACTIVE)
            wal = path.with_name("meta.bin.wal")
            row = dict(name=name, mode=mode, engine=engine, n=16384 if seed == large else 256,
                       wal=wal.stat().st_size, wal_sha=sha(wal), **lab.prepare(s))
            require(row["active"]["wals"] == (101 if mode == "eager" else 1), name)
            if seed == large:
                row["large_open_ms"] = lab.elapsed(read, s, "large", 256)
                row["active"] = lab.inspect_server(s)
                require(row["active"]["wals"] == 2, name)
            row["start_snapshot"] = sha(path)
            servers.append((s, row))
            print(name, row["active"]["wals"], row["wal"], flush=True)

        for engine in ("sqlite", "pg"):
            modes = ["before", "after", "eager"]
            for i in range(3):
                for mode in modes[i:] + modes[:i]:
                    add(engine, mode, i+1, source)
        for mode in ("before", "after"):
            add("sqlite", mode, "large", large)
        started = time.strftime("%FT%TZ", time.gmtime())
        lab.measure(servers, 1800)
        for s, row in servers:
            path = graph(s.work, "large" if row["n"] == 16384 else lab.ACTIVE)
            if row["n"] == 16384:
                row["large_restore_ms"] = lab.elapsed(read, s, "large", 256)
                row["restored"] = lab.inspect_server(s)
            row["end_snapshot"] = sha(path)
            with path.open("rb") as f:
                row["covered"] = f'"wal_prefix_bytes":{row["wal"]},'.encode() in f.read(2048)
            require(row["wal_sha"] == sha(path.with_name("meta.bin.wal")), "WAL changed")
            require(row["seconds"] >= 1800 and row["restored"]["wals"] == row["active"]["wals"], row["name"])
    return dict(start=started, rows=[r for _, r in servers])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "output"):
        parser.add_argument(key, type=Path)
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    lab.pgbin = args.pgbin.resolve(strict=True)
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 8 * 2**30, "output or space")
    hashes = {k: sha(v) for k, v in binaries.items()}
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="build-idle-") as tmp:
        result = run(Path(tmp), binaries)
        with args.output.open("x") as f:
            json.dump(dict(sha256=hashes, **result), f, indent=2)
            f.write("\n")
