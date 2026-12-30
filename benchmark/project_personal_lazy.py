#!/usr/bin/env python3
"""Compare Personal C and C+A on one disposable migrated project (macOS)."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
import hashlib
import json
import math
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
from threading import Barrier
from time import perf_counter, sleep

from project_idle import usage
from project_personal_first_open import sampling
from project_personal_integrity import api, call, listing, personal, process, require, wait_for
from project_personal_migration import (
    CASES,
    MODEL,
    TARGET,
    metrics,
    rank,
    precompute,
    replay_encoder,
    seed_vectors,
)
from project_personal_ram import loaded

N = 4096
MIB = 2**20


def latency(values):
    return {f"p{p}_ms": round(sorted(values)[math.ceil(len(values) * p / 100) - 1], 2) for p in (50, 95, 99)}


def default_idle(root, binary):
    # Keep one client attached. A direct vector read needs no model or queue activity.
    state = root / "state"
    with process([binary, "personal", "serve", "-state", state], root, {"HOME": str(root)}):
        wait_for(lambda: (state / "registry.sock").is_socket())
        uid = next(iter(listing(state)))
        with personal(state, id=uid) as sock:
            pid = listing(state)[uid]["pid"]
            query = dict(collection="_memories_local", vector=[1] + [0] * 767, k=5)
            require(not loaded(pid), "eager startup")
            hits = api(sock, "search", query)["results"]
            require(len(hits) == 5 and loaded(pid) == ["_memories_local"], "first activation")
            start = perf_counter()
            u = usage(pid)
            while loaded(pid):
                require(perf_counter() - start < 370, "no default eviction")
                sleep(2)
            elapsed = perf_counter() - start
            end = usage(pid)
            require(elapsed >= 298, "evicted early")
            t = perf_counter()
            require(api(sock, "search", query)["results"] == hits, "changed after idle")
            return dict(
                elapsed_s=round(elapsed, 2),
                cpu_s=round(end["cpu_s"] - u["cpu_s"], 3),
                before_mib=round(u["rss"] / MIB, 2),
                after_mib=round(end["rss"] / MIB, 2),
                reopen_ms=round((perf_counter() - t) * 1000, 2),
            )


@contextmanager
def migrated(root, before, after, weights, cache, *, residents=(), local_size=N):
    state, project = root / "state", root / "project"
    project.mkdir()
    storage = project / ".levara"
    seed = root / "seed"
    dbfile = (storage / "data/levara.db").as_uri() + "?mode=rw"
    env = {"HOME": str(root)}
    with replay_encoder(root, weights, cache, [N]) as (model, srv, rows):

        def flags(dim):
            return [
                "-state",
                state,
                "-embed-endpoint",
                f"http://127.0.0.1:{srv.server_port}/v1/embeddings",
                "-embed-model",
                MODEL if dim == 128 else TARGET,
                "-embed-dim",
                str(dim),
            ]

        @contextmanager
        def serve(binary, dim, *args):
            with process([binary, "personal", "serve", *flags(dim), *args], root, env) as proc:
                wait_for(lambda: (state / "registry.sock").is_socket())
                yield proc.pid

        with serve(before, 128), personal(state, project=str(project)) as sock:
            uid = next(iter(listing(state)))
            seed_vectors(sock, srv, rows[:32])
        sizes = {"local": local_size, "cold1": N, "cold2": N}
        sizes.update({name: 32 for name in residents})
        with closing(sqlite3.connect(dbfile, uri=True)) as db, db:
            db.executemany(
                """INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
                VALUES(?,?,?,'fact','',?,'memory','fact','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
                ((name + k, k, v, name) for name, size in sizes.items() for k, v in rows[:size]),
            )
        receipt = json.loads(
            subprocess.check_output(
                [after, "personal", "migrate", "-id", uid, *flags(768)], cwd=root, env=env
            )
        )
        require(receipt["collections"] == sizes, receipt)
        storage.rename(seed)
        yield model, srv, rows, serve, state, uid, seed, storage, dbfile


def run(root, before, after, weights, cache, *, lazy_pairs=0):
    with migrated(root, before, after, weights, cache) as fixture:
        model, srv, rows, serve, state, uid, seed, storage, dbfile = fixture
        table = dict(rows)
        expected = {f"write{i}": dict(rows[32 + i * 32 : 64 + i * 32]) for i in range(2)}

        def check_writes(sock):
            with closing(sqlite3.connect(dbfile, uri=True)) as db:
                ids = {
                    (n, k): mid
                    for n, k, mid in db.execute(
                        "SELECT collection_name,key,id FROM memories WHERE collection_name LIKE 'write%'"
                    )
                }
            require(len(ids) == 64, "missing SQL writes")
            for name, items in expected.items():
                hits = api(
                    sock,
                    "search",
                    dict(collection="_memories_" + name, vector=list(srv.docs["m00 " + table["m00"]]), k=32),
                )["results"]
                require(
                    len(hits) == 32
                    and {h["id"]: h["metadata"]["value"] for h in hits}
                    == {ids[name, k]: v for k, v in items.items()},
                    "missing or stale vector",
                )

        def measure(binary, mode):
            shutil.copytree(seed, storage)
            srv.seen.clear()
            srv.asked.clear()
            opts = ["-project-idle-timeout=1s"] if mode == "idle" else []
            eager = mode == "before" and not lazy_pairs
            if eager and before == after:
                opts = ["-project-idle-timeout=0"]
            out = {"mode": mode}
            with serve(binary, 768, *opts) as rp, sampling(rp) as sample:
                registry_cpu = usage(rp, children=True)["cpu_s"]
                start = perf_counter()
                with personal(state, id=uid) as sock:
                    pid = listing(state)[uid]["pid"]
                    u = usage(pid)
                    out.update(
                        open_ms=round((perf_counter() - start) * 1000, 2),
                        ready_mib=round(u["rss"] / MIB, 2),
                        open_cpu_s=round(u["cpu_s"], 3),
                        ready=loaded(pid),
                    )
                    all_names = ["_memories_cold1", "_memories_cold2", "_memories_local"]
                    require(sample["pid"] == pid and out["ready"] == (all_names if eager else []), out)
                    barrier = Barrier(5, timeout=10)

                    def writer(i):
                        name = f"write{i // 2}"
                        times = []
                        barrier.wait()
                        first = perf_counter()
                        for n, (k, v) in enumerate(list(expected[name].items())[i % 2 :: 2]):
                            sleep(max(0, first + n * 0.110 - perf_counter()))
                            t = perf_counter()
                            call(
                                sock,
                                "save_memory",
                                collection=name,
                                key=k,
                                value=v,
                                room="memory",
                                hall="fact",
                            )
                            times.append((perf_counter() - t) * 1000)
                        return times

                    with ThreadPoolExecutor(4) as pool:
                        tasks = [pool.submit(writer, i) for i in range(4)]
                        reads, ranks, hits = [], [], []
                        m0 = usage(model.pid)
                        barrier.wait()
                        t0 = perf_counter()
                        for i, (_, query) in enumerate(CASES):
                            t = perf_counter()
                            result = call(sock, "recall_memory", collection="local", query=query)["results"]
                            reads.append((perf_counter() - t) * 1000)
                            require(
                                result
                                and all(
                                    h["id"] == "local" + h["key"] and h["value"] == table[h["key"]]
                                    for h in result
                                ),
                                "wrong project data",
                            )
                            keys = [h["key"] for h in result]
                            hits.append(keys)
                            ranks.append(rank(keys, f"m{i:02}"))
                        writes = [t for f in tasks for t in f.result()]
                    end = usage(pid)
                    if lazy_pairs:
                        out.update(
                            write_ms=[round(t, 3) for t in writes], read_ms=[round(t, 3) for t in reads]
                        )
                    out.update(
                        wall_ms=round((perf_counter() - t0) * 1000, 2),
                        cpu_s=round(end["cpu_s"] - u["cpu_s"], 3),
                        model_cpu_s=round(usage(model.pid)["cpu_s"] - m0["cpu_s"], 3),
                        first_ms=round(reads[0], 2),
                        quality=metrics(ranks),
                        read=latency(reads),
                        warm=latency(reads[1:]),
                        write=latency(writes),
                        top10=hashlib.sha256(json.dumps(hits).encode()).hexdigest(),
                    )
                    with closing(sqlite3.connect(dbfile, uri=True)) as db:
                        wait_for(
                            lambda: db.execute(
                                "SELECT count(*) FROM memory_index_jobs WHERE status='completed'"
                            ).fetchone()[0]
                            == 64
                        )
                        require(
                            db.execute("SELECT count(*),sum(attempts) FROM memory_index_jobs").fetchone()
                            == (64, 64),
                            "extra attempts",
                        )
                    out.update(
                        drained_ms=round((perf_counter() - t0) * 1000, 2),
                        peak_mib=round(sample["rss"] / MIB, 2),
                        drained_cpu_s=round(usage(pid)["cpu_s"] - u["cpu_s"], 3),
                    )
                    require(
                        len(srv.seen) == 64 and srv.asked == [q for _, q in CASES],
                        "unexpected model requests",
                    )
                    check_writes(sock)
                    out["active"] = loaded(pid)
                    if not eager:
                        require(not any("cold" in n for n in out["active"]), "opened untouched collection")
                    if mode == "idle":
                        wait_for(lambda: not loaded(pid))
                        out["idle_mib"] = round(usage(pid)["rss"] / MIB, 2)
                        t = perf_counter()
                        check_writes(sock)
                        out["recheck_ms"] = round((perf_counter() - t) * 1000, 2)
                        require(
                            loaded(pid) == ["_memories_write0", "_memories_write1"], "non-selective reopen"
                        )
                    close_start = perf_counter()
                out["close_ms"] = round((perf_counter() - close_start) * 1000, 2)
                if lazy_pairs:
                    out["registry_with_child_cpu_s"] = round(
                        usage(rp, children=True)["cpu_s"] - registry_cpu, 4
                    )
                    out["peak_through_close_mib"] = round(sample["rss"] / MIB, 2)
                    out["tail_bytes"] = []
                    for name in expected:
                        directory = storage / "data/personal/collections" / ("_memories_" + name)
                        wal = (directory / "meta.bin.wal").read_bytes()
                        snapshot = json.loads((directory / "hnsw.snapshot").read_text())
                        prefix = snapshot["wal_prefix_bytes"]
                        require(0 <= prefix <= len(wal), "bad prefix length")
                        require(
                            hashlib.sha256(wal[:prefix]).hexdigest() == snapshot["wal_prefix_sha256"],
                            "bad prefix",
                        )
                        out["tail_bytes"].append(len(wal) - prefix)
                out["reopen"] = []
                for _ in range(2 if lazy_pairs else 1):
                    with personal(state, id=uid) as sock:
                        pid = listing(state)[uid]["pid"]
                        u = usage(pid)
                        start = perf_counter()
                        check_writes(sock)
                        out["reopen"].append(
                            dict(
                                ms=round((perf_counter() - start) * 1000, 2),
                                cpu_ms=round((usage(pid)["cpu_s"] - u["cpu_s"]) * 1000, 2),
                            )
                        )
                        require(len(srv.seen) == 64, "re-embedded completed jobs")
            shutil.rmtree(storage)
            print(
                mode,
                out["open_ms"],
                out["peak_mib"],
                out["write"],
                out["first_ms"],
                out["drained_cpu_s"],
                flush=True,
            )
            return out

        pair = [(before, "before"), (after, "default")]
        order = [item for i in range(lazy_pairs or 3) for item in (pair[::-1] if i % 2 else pair)]
        order.insert(2, (after, "idle"))
        results = [measure(b, m) for b, m in order]
        require(len({r["top10"] for r in results}) == 1, "rank mismatch")
        # Stop the encoder mid-request. All acknowledged SQL writes must survive
        # even though some jobs are running and the rest have not been claimed.
        shutil.copytree(seed, storage)
        srv.seen.clear()
        srv.block, srv.stop_at = True, 0

        def jobs():
            with closing(sqlite3.connect(dbfile, uri=True)) as db:
                return {
                    i: (status, attempts)
                    for i, status, attempts in db.execute("SELECT id,status,attempts FROM memory_index_jobs")
                }

        with serve(after, 768, "-project-idle-timeout=1s"):
            try:
                with personal(state, id=uid, kill=True) as sock:

                    def save(item):
                        name, k, v = item
                        call(sock, "save_memory", collection=name, key=k, value=v, room="memory", hall="fact")

                    with ThreadPoolExecutor(4) as pool:
                        list(
                            pool.map(
                                save,
                                ((name, k, v) for name, items in expected.items() for k, v in items.items()),
                            )
                        )
                    require(srv.hit.wait(10), "no running job")
                interrupted = jobs()
                running = sum(s == "running" for s, _ in interrupted.values())
                require(
                    len(interrupted) == 64
                    and 0 < running < 64
                    and all(s in ("pending", "running") for s, _ in interrupted.values()),
                    "missing queued writes",
                )
            finally:
                srv.block = False
                srv.resume.set()
            with personal(state, id=uid) as sock:
                wait_for(lambda: all(s == "completed" for s, _ in jobs().values()))
                require(
                    jobs() == {i: ("completed", a + 1) for i, (_, a) in interrupted.items()}, "retry mismatch"
                )
                check_writes(sock)
                pid = listing(state)[uid]["pid"]
                require(
                    loaded(pid) == ["_memories_write0", "_memories_write1"], "queue touched cold collection"
                )
                wait_for(lambda: not loaded(pid))
                check_writes(sock)
        with serve(after, 768, "-project-idle-timeout=0"), personal(state, id=uid):
            require(len(loaded(listing(state)[uid]["pid"])) == 5, "eager fallback")
        require(len(srv.seen) == 64 + running, "unexpected encoding after retry")
        results[2]["recovery"] = dict(
            running=running, pending=64 - running, completed=64, model_requests=len(srv.seen)
        )
        return results


def save_results(path, root, before, after, runs, idle):
    result = dict(encoder=json.loads((root / "build.json").read_text()), runs=runs, idle=idle)
    for label, src in (("before", before), ("after", after), ("stand", Path(__file__))):
        with src.open("rb") as f:
            result[label + "_sha256"] = hashlib.file_digest(f, "sha256").hexdigest()
    with path.open("x") as f:
        json.dump(result, f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    before, after, weights = [Path(p).resolve(strict=True) for p in sys.argv[1:4]]
    with tempfile.TemporaryDirectory(prefix="lv-ca-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        precompute(root, weights, N)
        pairs = 10 if sys.argv[5:] == ["--compare-lazy"] else 0
        runs = run(root, before, after, weights, root, lazy_pairs=pairs)
        idle = None if pairs else default_idle(root, after)
        save_results(Path(sys.argv[4]), root, before, after, runs, idle)
