#!/usr/bin/env python3
"""Force one live Personal rebuild per disposable project copy (macOS)."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import hashlib
import json
import math
from pathlib import Path
import shutil
import sqlite3
import struct
import sys
import tempfile
from threading import Barrier
from time import perf_counter, sleep

from project_idle import usage
from project_personal_first_open import sampling
from project_personal_integrity import api, call, listing, personal, require, wait_for
from project_personal_lazy import MIB, N, latency, migrated
from project_personal_migration import CASES, metrics, precompute, rank
from project_personal_mixed import verify_log
from project_personal_ram import loaded
from project_personal_semantic import post


def prime(wal, size):
    # Repeat complete valid upsert frames in the disposable fixture. SQL
    # and vectors are unchanged, but the next delete crosses the threshold.
    with wal.open("rb") as f:
        for _ in range(size - 1):
            (length,) = struct.unpack("<I", f.read(4))
            f.seek(length, 1)
        end = f.tell()
        require(
            4 + struct.unpack("<I", f.read(4))[0] + end == wal.stat().st_size,
            "seed size",
        )
        f.seek(0)
        with wal.open("ab") as dest:
            dest.write(f.read(end))


def series(root, before, after, weights, cache, size, pairs, preencoded):
    with migrated(root, before, after, weights, cache, local_size=size) as fixture:
        model, srv, rows, serve, state, uid, seed, storage, dbfile = fixture
        directory = storage / "data/personal/collections/_memories_local"
        wal = directory / "meta.bin.wal"
        queries = post(model.port_full, [q for _, q in CASES])
        additions = [("new" + k, v) for k, v in rows[32:128]]
        for i in range(0, len(additions), 32):
            texts = [" ".join(row) for row in additions[i : i + 32]]
            srv.docs.update(zip(texts, post(model.port_full, texts), strict=True))
        removed = ["local" + k for k, _ in rows[size - 97 : size]]
        final = dict(rows[: size - 97] + additions)
        exact = [
            set(
                sorted(
                    final,
                    key=lambda k: math.sumprod(q, srv.docs[k + " " + final[k]]),
                    reverse=True,
                )[:5]
            )
            for q in queries
        ]

        # Isolate Python JSON encoding and its GIL contention from HTTP time.
        bodies = {}
        for name in ("local", "cold1"):
            for i, vector in enumerate(queries):
                body = dict(collection="_memories_" + name, vector=vector, k=5)
                bodies[name, i] = json.dumps(body).encode() if preencoded else body

        def read(sock, name, i):
            hits = api(sock, "search", bodies[name, i])["results"]
            require(
                len(hits) == 5
                and all(h["metadata"]["collection"] == name for h in hits),
                "cross collection",
            )
            return [h["metadata"]["key"] for h in hits]

        seed.rename(storage)
        prime(wal, size)
        with serve(before, 768), personal(state, id=uid) as sock:
            read(sock, "local", 0)
        require(
            len(json.loads((directory / "hnsw.snapshot").read_text())["nodes"])
            == 2 * size - 1,
            "warm seed",
        )
        storage.rename(seed)
        print("ready", size, flush=True)

        def run(binary, mode):
            shutil.copytree(seed, storage)
            out = dict(size=size, mode=mode)
            srv.seen.clear()
            with serve(binary, 768) as rp, sampling(rp) as sample:
                initial = usage(rp, children=True)
                with personal(state, id=uid) as sock:
                    pid = listing(state)[uid]["pid"]
                    for name in ("local", "cold1"):
                        read(sock, name, 0)
                    inode = wal.stat().st_ino
                    barrier = Barrier(7, timeout=15)

                    def lane(kind, j):
                        times, ranks = [], []
                        barrier.wait()
                        probes = []
                        start = perf_counter()
                        for n in range(48):
                            # Use the first 16 neighbour reads as a burst to
                            # sample short builds within the HTTP rate budget.
                            burst = kind == "cold1" and n < 16
                            if not burst:
                                sleep(max(0, start + n * 0.03 - perf_counter()))
                            t = perf_counter()
                            if kind == "insert":
                                k, v = additions[2 * n + j]
                                call(
                                    sock,
                                    "save_memory",
                                    collection="local",
                                    key=k,
                                    value=v,
                                    room="memory",
                                    hall="fact",
                                )
                            elif kind == "delete":
                                call(
                                    sock,
                                    "delete_memory",
                                    memory_id=removed[1 + 2 * n + j],
                                )
                            else:
                                i = n % 32
                                ranks.append(rank(read(sock, kind, i), f"m{i:02}"))
                            times.append(round(1000 * (perf_counter() - t), 3))
                            if burst:
                                probes.append((t, times[-1], ranks[-1]))
                        if probes:
                            out["probes"] = probes
                        return kind, times, ranks

                    def drained():
                        streams = [task.result() for task in tasks]
                        with closing(sqlite3.connect(dbfile, uri=True)) as db:
                            wait_for(
                                lambda: not db.execute(
                                    "SELECT 1 FROM memory_index_jobs WHERE status!='completed' LIMIT 1"
                                ).fetchone()
                            )
                        return streams, perf_counter()

                    with ThreadPoolExecutor(7) as pool:
                        tasks = [
                            pool.submit(lane, k, j)
                            for k in ("local", "cold1", "insert", "delete")
                            for j in range(1 if k in ("local", "cold1") else 2)
                        ]
                        completed = pool.submit(drained)
                        u = usage(pid)
                        start = perf_counter()
                        call(sock, "delete_memory", memory_id=removed[0])
                        while not any(directory.glob(".compact-*.wal")):
                            require(
                                perf_counter() - start < 10
                                and wal.stat().st_ino == inode,
                                "missed rebuild",
                            )
                            sleep(0.001)
                        t = perf_counter()
                        barrier.wait()
                        while wal.stat().st_ino == inode:
                            require(perf_counter() - t < 30, "unpublished WAL")
                            sleep(0.001)
                        out["publish_ms"] = round(1000 * (perf_counter() - t), 2)
                        streams, finish = completed.result()
                        out["probes"] = [
                            [round((sent - t) * 1000, 3), ms, hit]
                            for sent, ms, hit in out["probes"]
                        ]
                        out["queue_s"] = round(finish - start, 3)
                    with closing(sqlite3.connect(dbfile, uri=True)) as db:
                        end = usage(pid)
                        out.update(
                            elapsed_s=round(perf_counter() - start, 3),
                            cpu_s=round(end["cpu_s"] - u["cpu_s"], 3),
                            rss_mib=round(end["rss"] / MIB, 2),
                        )
                        jobs, attempts = db.execute(
                            "SELECT count(*),sum(attempts) FROM memory_index_jobs"
                        ).fetchone()
                        require(
                            jobs == attempts == 193 and len(srv.seen) == 96,
                            (jobs, attempts, len(srv.seen)),
                        )
                        live = {
                            mid: (k, v)
                            for mid, k, v in db.execute(
                                "SELECT id,key,value FROM memories WHERE collection_name='local'"
                            )
                        }
                        require(
                            len(live) == size - 1 and dict(live.values()) == final,
                            "SQL divergence",
                        )
                    require(
                        loaded(pid) == ["_memories_cold1", "_memories_local"],
                        "active set",
                    )
                    close = perf_counter()
                out.update(
                    close_ms=round(1000 * (perf_counter() - close), 2),
                    peak_mib=round(sample["rss"] / MIB, 2),
                    tree_cpu_s=round(
                        usage(rp, children=True)["cpu_s"] - initial["cpu_s"], 3
                    ),
                )
                out["wal_bytes"], _, out["nodes"] = verify_log(
                    directory, "local", live, [[mid] for mid in removed], srv.docs, True
                )
                require(size - 1 <= out["nodes"] <= size - 1 + 96, "uncompacted graph")
                for name in ("local", "cold1", "insert", "delete"):
                    times = [v for k, values, _ in streams if k == name for v in values]
                    out[name] = dict(**latency(times), samples_ms=times)
                    if name in ("local", "cold1"):
                        out[name]["labeled"] = metrics(
                            next(r for k, _, r in streams if k == name)
                        )
                with personal(state, id=uid) as sock:
                    start = perf_counter()
                    top = [read(sock, "local", 0)]
                    out["reopen_ms"] = round(1000 * (perf_counter() - start), 2)
                    top.extend(read(sock, "local", i) for i in range(1, 32))
                    out["exact_hits"] = sum(
                        len(keys.intersection(found))
                        for keys, found in zip(exact, top, strict=True)
                    )
                    out["labeled"] = metrics(
                        [rank(keys, f"m{i:02}") for i, keys in enumerate(top)]
                    )
            print(
                mode,
                size,
                out["publish_ms"],
                [out[k]["p99_ms"] for k in ("local", "cold1", "insert", "delete")],
                out["exact_hits"],
                out["labeled"]["top5"],
                flush=True,
            )
            shutil.rmtree(storage)
            return out

        builds = [(before, "before"), (after, "after")]
        return [
            run(*b)
            for i in range(pairs)
            for b in (builds if i % 2 == 0 else reversed(builds))
        ]


def report(before, after, weights, cache, path, pairs=8, preencoded=False):
    result = dict(encoder=json.loads((cache / "build.json").read_text()), runs=[])
    result["preencoded"] = preencoded
    for label, src in (
        ("before", before),
        ("after", after),
        ("stand", Path(__file__)),
        ("http", Path(__file__).with_name("project_personal_integrity.py")),
        ("fixture", Path(__file__).with_name("project_personal_lazy.py")),
    ):
        with src.open("rb") as f:
            result[label + "_sha256"] = hashlib.file_digest(f, "sha256").hexdigest()
    for size in (N // 2, N):
        with tempfile.TemporaryDirectory(prefix="lv-rb-", dir="/tmp") as tmp:
            result["runs"].extend(
                series(Path(tmp).resolve(), before, after, weights, cache, size, pairs, preencoded)
            )
    with path.open("x") as f:
        json.dump(result, f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    before, after, weights = [Path(p).resolve(strict=True) for p in sys.argv[1:4]]
    with tempfile.TemporaryDirectory(prefix="lv-vec-", dir="/tmp") as tmp:
        cache = Path(tmp)
        precompute(cache, weights, N)
        report(before, after, weights, cache, Path(sys.argv[4]), preencoded="--preencoded" in sys.argv[5:])
