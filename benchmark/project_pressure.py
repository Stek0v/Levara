#!/usr/bin/env python3
"""macOS pressure checks for two variant A binaries, using only private fixtures."""
import argparse
import concurrent.futures
import contextlib
import errno
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import random
import shutil
import sqlite3
import subprocess
import tempfile
import threading
import time

import project_idle as lab
from project_recovery import graph, coverage, require


def vec(i, dim):
    rng = random.Random(i)
    return [rng.randrange(-9, 10) for _ in range(dim)]


def record(i, dim, project="large"):
    return dict(id=str(i), vector=vec(i, dim), metadata=dict(project=project, n=i))


def insert(s, name, rows):
    result = s.post("batch_insert", collection=name, records=rows)
    require(result["inserted"] == len(rows) and result["failed"] == 0, result)


def fixture(binary, root, n, dim):
    root.mkdir()
    with lab.serve(binary, root, dim=dim) as s:
        for i in range(0, n, 256):
            insert(s, "large", [record(j, dim) for j in range(i, min(i + 256, n))])
        insert(s, "hot", [record(i, dim, "hot") for i in range(32)])
        insert(s, "cold", [record(0, dim, "cold")])
    require(coverage(graph(root, "large")) == 0, "expected full WAL tail")


def read(s, name, dim):
    body = dict(collection=name, vector=vec(0, dim), k=5)
    conn = http.client.HTTPConnection(lab.HOST, s.http, timeout=300)
    try:
        conn.request("POST", "/api/v1/search", json.dumps(body), {"Content-Type": "application/json"})
        res = conn.getresponse()
        data = json.loads(res.read())
        require(res.status == 200 and data["results"][0]["metadata"] == {"project": name, "n": 0}, str(data)[:320])
    finally:
        conn.close()



def wait_eviction(s, deadline=12):
    until = lab.clock() + deadline
    while "idle eviction: native=" not in (s.work / "log").read_text():
        require(lab.clock() < until, "idle timeout")
        time.sleep(.005)


def neighbor(s, dim, stop, write):
    samples = []
    while not stop.is_set():
        start = lab.clock()
        if write:
            insert(s, "hot", [record(100 + len(samples), dim, "hot")])
        else:
            read(s, "hot", dim)
        samples.append(round(1000 * (lab.clock() - start), 4))
        time.sleep(.002)
    samples.sort()
    require(len(samples) > 25, "missing neighbor traffic")
    return dict(n=len(samples), p50=samples[len(samples)//2], p99=samples[math.ceil(.99*len(samples))-1],
                worst=samples[-1], slow=sum(x > 50 for x in samples))


def measure(binary, root, dim, n):
    path = graph(root, "large")
    wal = path.with_name("meta.bin.wal")
    cold = graph(root, "cold").with_name("meta.bin")
    unchanged = cold.stat().st_mtime_ns
    row = dict(n=n, dim=dim, wal=wal.stat().st_size, sha=hashlib.sha256(wal.read_bytes()).hexdigest())
    with lab.serve(binary, root, "1s", dim=dim) as s:
        row["open_ms"] = lab.elapsed(read, s, "large", dim)
        read(s, "hot", dim)
        start = lab.usage(s.pid)
        stop = threading.Event()
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            lanes = [pool.submit(neighbor, s, dim, stop, w) for w in (False, True)]
            try:
                wait_eviction(s)
            finally:
                stop.set()
            row["reads"], row["writes"] = [f.result() for f in lanes]
        row.update(prefix=coverage(path), snapshot=path.stat().st_size, rss=start["rss"])
        require("idle eviction: native=1" in (root / "log").read_text(), "hot project evicted")
        require(lab.inspect_server(s)["wals"] == 1, "expected only the hot WAL")
        cpu = lab.usage(s.pid)["cpu_s"]
        with concurrent.futures.ThreadPoolExecutor(1) as pool:
            reopen = pool.submit(lab.elapsed, read, s, "large", dim)
            time.sleep(.03)
            require(not reopen.done(), "missed cold open")
            row["hot_during_open_ms"] = lab.elapsed(read, s, "hot", dim)
            row["reopen_ms"] = reopen.result()
        row["reopen_cpu_ms"] = round(1000*(lab.usage(s.pid)["cpu_s"]-cpu), 3)
        row["heap"] = lab.inspect_server(s)["heap"]
        read(s, "hot", dim)
    require(cold.stat().st_mtime_ns == unchanged, "cold project touched")
    return row


def large_trials(root, binaries):
    rows = []
    for n, dim in ((8192, 256), (16384, 256), (65536, 32)):
        source = root / str(n)
        fixture(binaries["before"], source, n, dim)
        for i in range(3 if n == 8192 else 1):
            for mode in (["before", "after"] if i % 2 == 0 else ["after", "before"]):
                with tempfile.TemporaryDirectory(dir=root) as tmp:
                    work = Path(tmp) / "copy"
                    shutil.copytree(source, work)
                    row = dict(mode=mode, **measure(binaries[mode], work, dim, n))
                    require(row["prefix"] == (row["wal"] if n == 8192 else 0), row)
                    print(mode, n, row["reopen_ms"], row["reads"]["worst"], row["writes"]["worst"], flush=True)
                    rows.append(row)
    return rows

@contextlib.contextmanager
def volume(root):
    mount = root / "data"
    mount.mkdir()
    img = root / "pressure.dmg"
    cmd = ["hdiutil"]
    subprocess.run([*cmd, "create", "-quiet", "-size", "64m", "-fs", "HFS+", "-volname",
                    "LevaraTest", "-layout", "NONE", img], check=True)
    subprocess.run([*cmd, "attach", "-quiet", "-nobrowse", "-noautoopen", "-mountpoint", mount, img], check=True)
    try:
        if mount.stat().st_dev == root.stat().st_dev or not 16 << 20 < shutil.disk_usage(mount).total <= 64 << 20:
            raise RuntimeError("expected private 64 MiB volume")
        yield mount
    finally:
        subprocess.run([*cmd, "detach", "-quiet", mount], check=True)

def fill(v):
    require(v.stat().st_dev != v.parent.stat().st_dev and shutil.disk_usage(v).total <= 64 << 20,
            "refusing to fill unverified volume")
    path = v / "ballast"
    with path.open("xb", buffering=0) as f:
        for size in (1 << 20, 4096):
            block = b"x" * size
            try:
                while f.tell() <= 64 << 20:
                    f.write(block)
                raise RuntimeError("limit did not hold")
            except OSError as exc:
                if exc.errno != errno.ENOSPC:
                    raise
    require(shutil.disk_usage(v).free < 4096, "volume not full")
    return path


def put(s, key, rev, padding=0):
    s.post("insert", collection="ledger", id=key, vector=vec(0, 256),
           metadata={"rev": rev, "pad": "x"*padding})


def inventory(s):
    try:
        hits = s.post("search", collection="ledger", vector=vec(0, 256), k=512)["results"]
    except RuntimeError as err:
        if "json:" in str(err):
            return "invalid JSON"
        raise
    values = {r["id"]: r["metadata"]["rev"] for r in hits}
    require(len(values) == len(hits), "duplicate ID")
    return values


def native_failure(binary, work, mode, phase):
    with volume(work) as v:
        path = graph(work, "ledger")
        with lab.serve(binary, work, "30s") as s:
            put(s, "anchor", 1)
            # Keep metadata in one allocated block. Leave 288 bytes in the last WAL block.
            filler = "p" * 1660
            put(s, filler, 1)
            file = path.with_name("meta.bin.wal" if phase == "wal" else "meta.bin")
            start = file.stat().st_size
            ballast = fill(v)
            try:
                put(s, "anchor", 2, padding=100000 if phase == "metadata" else 0)
                raise RuntimeError("expected failed write")
            except RuntimeError as err:
                require("no space left on device" in str(err).lower() and file.name + ":" in str(err), err)
            partial = file.stat().st_size - start
            require(partial > 0, "no partial append")
            failed = inventory(s)
            ballast.unlink()
            try:
                put(s, "later", 3)
                accepted = True
            except RuntimeError as err:
                require("no space left on device" in str(err).lower(), err)
                accepted = False
            retry = inventory(s)
            s.crash()
        expected = {"anchor": 1, filler: 1}
        if mode == "after":
            require(failed == expected and accepted and retry == {**expected, "later": 3}, "online recovery")
        if accepted:
            expected["later"] = 3
        with lab.serve(binary, work, "30s") as s:
            require(inventory(s) == expected, "incorrect state after kill")
        return dict(partial_bytes=partial, visible_rev=failed["anchor"], retry_ack=accepted,
                    retry_readable=retry == expected, restored=len(expected))


def snapshot_failure(binary, work):
    with volume(work) as v:
        path = graph(work, "ledger")
        wal = path.with_name("meta.bin.wal")
        expected = {str(i): i for i in range(128)}
        with lab.serve(binary, work, "1s") as s:
            insert(s, "ledger", [dict(id=str(i), vector=vec(i, 256), metadata=dict(rev=i)) for i in range(128)])
            old = path.read_bytes()
            ballast = fill(v)
            wait_eviction(s)
            require("no space left on device" in (work / "log").read_text().lower(), "missing ENOSPC")
            require(path.read_bytes() == old and not list(path.parent.glob(".hnsw-snapshot-*")), "partial snapshot")
            ballast.unlink()
            require(inventory(s) == expected, "WAL replay after failed refresh")
            deadline = lab.clock() + 10
            while coverage(path) != wal.stat().st_size:
                require(lab.clock() < deadline, "snapshot retry timeout")
                time.sleep(.02)
            s.crash()
        with lab.serve(binary, work, "30s") as s:
            require(inventory(s) == expected, "lost records after snapshot retry")
        return dict(old_unchanged=True, restored=len(expected), prefix=coverage(path))


def sqlite_failure(binary, root):
    def save(key):
        result = s.tool("save_memory", collection="ledger", key=key, value=key+"-"+"a"*1800,
                        room="test", hall="fact")
        require(json.loads(result)["ok"], "missing acknowledgement")

    with volume(root) as work:
        with lab.serve(binary, work, "30s") as s:
            s.connect()
            save("old")
            ballast = fill(work)
            try:
                save("full")
                raise RuntimeError("expected SQLite failure")
            except RuntimeError as err:
                require("disk I/O error" in str(err) or "database or disk is full" in str(err), err)
            ballast.unlink()
            save("new")
            s.crash()
        with lab.serve(binary, work, "30s"), contextlib.closing(sqlite3.connect(work / "levara.db")) as db:
            require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "integrity")
            values = dict(db.execute("SELECT key,value FROM memories WHERE collection_name='ledger'"))
            require(values == {key: key+"-"+"a"*1800 for key in ["old", "new"]}, "SQLite state")
        return dict(integrity="ok", restored=len(values))


def disk_trials(root, binaries):
    rows = []
    for mode, binary in binaries.items():
        for phase in ("wal", "metadata", "snapshot", "sqlite"):
            with tempfile.TemporaryDirectory(dir=root) as tmp:
                work = Path(tmp)
                if phase == "sqlite":
                    row = sqlite_failure(binary, work)
                elif phase == "snapshot":
                    row = snapshot_failure(binary, work)
                else:
                    row = native_failure(binary, work, mode, phase)
                print(mode, phase, row, flush=True)
                rows.append(dict(mode=mode, phase=phase, **row))
    return rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "output"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    binaries = {key: getattr(args, key).resolve(strict=True) for key in ("before", "after")}
    require(not args.output.exists() and shutil.disk_usage("/tmp").free > 14 * 2**30, "output or space")
    hashes = {k: hashlib.sha256(path.read_bytes()).hexdigest() for k, path in binaries.items()}
    with tempfile.TemporaryDirectory(prefix="lev-pressure-", dir="/tmp") as tmp:
        root = Path(tmp)
        rows = large_trials(root, binaries)
        disks = disk_trials(root, binaries)
        with args.output.open("x") as out:
            json.dump(dict(sha256=hashes, large=rows, disk=disks), out, indent=2)
            out.write("\n")
