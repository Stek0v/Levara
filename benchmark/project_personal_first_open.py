#!/usr/bin/env python3
"""Paired offline migration and first-open measurements on macOS."""

from contextlib import contextmanager
import ctypes
import hashlib
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from threading import Event, Thread
from time import perf_counter

from project_idle import libproc, usage
from project_personal_integrity import call, listing, personal, process, require, wait_for
from project_personal_migration import (
    CASES,
    MODEL,
    TARGET,
    metrics,
    rank,
    precompute,
    replay_encoder,
    seed_vectors,
    seed_sql,
    tree,
)


@contextmanager
def sampling(registry_pid):
    stop = Event()
    sample = {"pid": 0, "rss": 0}

    def watch():
        pids = (ctypes.c_int * 2)()
        while not stop.wait(0.005):
            if sys.platform == "linux":
                if not sample["pid"]:
                    # The Go registry may fork the worker from any OS thread.
                    for children in Path(f"/proc/{registry_pid}/task").glob("*/children"):
                        try:
                            ids = children.read_text().split()
                        except FileNotFoundError:
                            continue
                        if ids:
                            sample["pid"] = int(ids[0])
                            break
                    if not sample["pid"]:
                        continue
                try:
                    status = Path(f"/proc/{sample['pid']}/status").read_text()
                except FileNotFoundError:
                    return
                for line in status.splitlines():
                    if line.startswith("VmHWM:"):
                        sample["rss"] = max(sample["rss"], int(line.split()[1]) * 1024)
                        break
                continue
            if not sample["pid"]:
                if libproc.proc_listchildpids(registry_pid, pids, ctypes.sizeof(pids)) <= 0:
                    continue
                sample["pid"] = pids[0]
            try:
                sample["rss"] = max(sample["rss"], usage(sample["pid"])["rss"])
            except OSError:
                return

    thread = Thread(target=watch)
    thread.start()
    try:
        yield sample
    finally:
        stop.set()
        thread.join()


def compare(root, binaries, model, srv, rows, order):
    project, state = root / "project", root / "state"
    project.mkdir(parents=True)
    env = {"HOME": str(root)}
    storage = project / ".levara"
    data = storage / "data"
    snapshot = data / "personal/collections/_memories_local/hnsw.snapshot"
    wal = snapshot.with_name("meta.bin.wal")
    table = dict(rows)

    def flags(dim):
        return [
            "-state",
            state,
            "-embed-endpoint",
            f"http://127.0.0.1:{srv.server_port}/v1/embeddings",
            "-embed-model",
            TARGET if dim == 768 else MODEL,
            "-embed-dim",
            str(dim),
        ]

    @contextmanager
    def registry(binary, dim):
        with process([binary, "personal", "serve", *flags(dim)], root, env) as proc:
            wait_for(lambda: (state / "registry.sock").is_socket())
            yield proc.pid

    with registry(binaries["before"], 128), personal(state, project=str(project)) as sock:
        uid = next(iter(listing(state)))
        seed_vectors(sock, srv, rows)
    seed_sql((data / "levara.db").as_uri() + "?mode=rw", rows)
    seed = root / "seed"
    storage.rename(seed)
    original = tree(seed / "data")

    def measure(binary):
        with registry(binary, 768) as registry_pid:
            with sampling(registry_pid) as sample:
                t = perf_counter()
                with personal(state, id=uid) as sock:
                    elapsed = perf_counter() - t
                    pid = listing(state)[uid]["pid"]
                    before = usage(pid)
                    require(sample["pid"] == pid and sample["rss"] > 0, "worker sampling failed")
                    opened_rss = max(before["rss"], sample["rss"])
                    model_start = usage(model.pid)
                    ranks, times, keys = [], [], []
                    for i, (_, query) in enumerate(CASES):
                        t = perf_counter()
                        hits = call(sock, "recall_memory", collection="local", query=query)["results"] or []
                        times.append((perf_counter() - t) * 1000)
                        require(
                            hits and all(h["key"] == h["id"] and table[h["key"]] == h["value"] for h in hits),
                            "empty or stale retrieval",
                        )
                        keys.append([h["key"] for h in hits])
                        ranks.append(rank(keys[-1], f"m{i:02}"))
                    end = usage(pid)
                    model_cpu = usage(model.pid)["cpu_s"] - model_start["cpu_s"]
                    result = dict(
                        open_ms=round(elapsed * 1000, 2),
                        open_cpu_s=round(before["cpu_s"], 3),
                        open_peak_rss_mib=round(opened_rss / 2**20, 2),
                        ready_rss_mib=round(before["rss"] / 2**20, 2),
                        reads_cpu_s=round(end["cpu_s"] - before["cpu_s"], 3),
                        model_reads_cpu_s=round(model_cpu, 3),
                        quality=metrics(ranks),
                        top10_sha256=hashlib.sha256(json.dumps(keys).encode()).hexdigest(),
                        **{
                            f"p{p}_ms": round(sorted(times)[math.ceil(p * len(times) / 100) - 1], 2)
                            for p in (50, 95, 99)
                        },
                    )
            t = perf_counter()
            with personal(state, id=uid):
                result["reopen_ms"] = round((perf_counter() - t) * 1000, 2)
            return result

    runs = []
    for label in order:
        binary = binaries[label]
        shutil.copytree(seed, storage)
        srv.seen.clear()
        cmd = [binary, "personal", "migrate", "-id", uid, *flags(768)]
        t = perf_counter()
        with subprocess.Popen(cmd, cwd=root, env=env, stdout=subprocess.PIPE) as p:
            _, status, ru = os.wait4(p.pid, 0)
            p.returncode = os.waitstatus_to_exitcode(status)
            elapsed = perf_counter() - t
            require(p.returncode == 0, "migration failed")
            receipt = json.load(p.stdout)
        require(
            receipt["collections"] == {"local": len(rows)} and tree(Path(receipt["backup"])) == original,
            "backup mismatch",
        )
        require(sorted(srv.seen) == sorted(k + " " + v for k, v in rows), "document mismatch")
        wal_hash = hashlib.sha256(wal.read_bytes()).hexdigest()
        require(not runs or runs[0]["wal_sha256"] == wal_hash, "different WAL")
        prepared = label == "after"
        require(snapshot.exists() == prepared, "unexpected initial snapshot state")
        stamp = snapshot.stat() if prepared else None
        srv.asked.clear()
        result = measure(binary)
        require(srv.asked == [q for _, q in CASES], "missing live query inference")
        require(not runs or result["top10_sha256"] == runs[0]["top10_sha256"], "ranked IDs changed")
        require(
            snapshot.is_file()
            and (
                not prepared
                or (
                    os.path.samestat(stamp, snapshot.stat())
                    and stamp.st_mtime_ns == snapshot.stat().st_mtime_ns
                )
            ),
            "snapshot was rebuilt",
        )
        require(hashlib.sha256(wal.read_bytes()).hexdigest() == wal_hash, "WAL changed on open")
        result.update(
            version=label,
            records=len(rows),
            wal_sha256=wal_hash,
            snapshot_reused=prepared,
            snapshot_bytes=snapshot.stat().st_size,
            migrate_s=round(elapsed, 3),
            migrate_cpu_s=round(ru.ru_utime + ru.ru_stime, 3),
            migrate_peak_rss_mib=round(ru.ru_maxrss / 2**20, 2),
        )
        print(len(rows), label, result["open_ms"], result["migrate_s"], result["quality"]["top5"], flush=True)
        runs.append(result)
        shutil.rmtree(storage)
    return runs


def run(before, after, weights, cache, sizes, order):
    results = []
    with tempfile.TemporaryDirectory(prefix="lv-open-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        with replay_encoder(root, weights, cache, sizes) as (model, srv, rows):
            for size in sizes:
                results.extend(
                    compare(
                        root / str(size), dict(before=before, after=after), model, srv, rows[:size], order
                    )
                )
    return results


if __name__ == "__main__":
    before, after, weights = [Path(x).resolve(strict=True) for x in sys.argv[1:4]]
    sizes = [4096, 8192, 16384]
    with tempfile.TemporaryDirectory(prefix="lv-docs-", dir="/tmp") as tmp:
        cache = Path(tmp).resolve()
        precompute(cache, weights, max(sizes))
        runs = run(before, after, weights, cache, sizes, ["before", "after", "after", "before"])
        with Path(sys.argv[4]).open("x") as f:
            json.dump(dict(encoder=json.loads((cache / "build.json").read_text()), runs=runs), f, indent=2)
            f.write("\n")
