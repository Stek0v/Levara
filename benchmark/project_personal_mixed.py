#!/usr/bin/env python3
"""Long mixed Personal run on a disposable migrated project (macOS)."""

from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, nullcontext
import hashlib
import json
import math
from pathlib import Path
import shutil
import sqlite3
import struct
import sys
import tempfile
from threading import Barrier, Event
from time import perf_counter, sleep

from project_idle import usage
from project_personal_first_open import sampling
from project_personal_integrity import api, call, listing, personal, require, wait_for
from project_personal_lazy import MIB, N, latency, migrated
from project_personal_migration import CASES, metrics, precompute, rank
from project_personal_ram import loaded
from project_personal_semantic import post


def verify_log(directory, name, live, deleted, docs, persistent=False, overload=False):
    # Inspect native truth independently of the SQL result filter.
    wal = directory / "meta.bin.wal"
    active, removed = {}, set()
    with wal.open("rb") as f:
        while header := f.read(4):
            (size,) = struct.unpack("<I", header)
            require(26 <= size <= 3 << 20, "bad frame length")
            body = f.read(size)
            require(len(body) == size, "truncated WAL")
            pos = 1
            fields = []
            for _ in range(3):
                (length,) = struct.unpack_from("<I", body, pos)
                pos += 4
                fields.append(body[pos : pos + length])
                pos += length
            require(pos + 12 == size, "bad WAL frame")
            raw_id, vector, metadata = fields
            mid = raw_id.decode()
            if body[0] == 2:
                require(not vector and not metadata and mid in active, "unmatched delete")
                del active[mid]
                removed.add(mid)
            else:
                require(body[0] == 1 and mid not in removed, "resurrected ID")
                active[mid] = (vector, json.loads(metadata))
    # A live checkpoint can occur partway through a wave of deletes.
    if persistent:
        require(removed <= set().union(*deleted), "unknown deletion")
        # During overload a deleted ID may never have reached the WAL.
        for lane in ([] if overload else deleted):
            remaining = [mid for mid in lane if mid in removed]
            require(not remaining or remaining == lane[-len(remaining) :], "WAL suffix")
    else:
        keep = len(removed) // len(deleted)
        require(keep % 8 == 4 and removed == {mid for lane in deleted for mid in lane[-keep:]}, "WAL suffix")
    require(active.keys() == live.keys(), "native ID mismatch")
    for mid, (key, value) in live.items():
        raw, meta = active[mid]
        require(
            (meta["memory_id"], meta["collection"], meta["owner_id"], meta["key"], meta["value"])
            == (mid, name, "", key, value),
            "stale metadata",
        )
        v = struct.unpack("<768f", raw)
        ref = docs[key + " " + value]
        require(all(math.isclose(a, b, abs_tol=1e-5) for a, b in zip(v, ref)), "stale vector")
    snapshot = json.loads((directory / "hnsw.snapshot").read_text())
    with wal.open("rb") as f:
        require(
            snapshot["wal_prefix_bytes"] == wal.stat().st_size
            and snapshot["wal_prefix_sha256"] == hashlib.file_digest(f, "sha256").hexdigest(),
            "snapshot coverage",
        )
    return wal.stat().st_size, len(removed), len(snapshot["nodes"])


def _mixed_runs(root, before, after, weights, cache, cycles, persistent, observe, modes, overload):
    names = ["mix0", "mix1"]
    with migrated(root, before, after, weights, cache, residents=names if persistent else ()) as fixture:
        model, srv, rows, serve, state, uid, seed, storage, dbfile = fixture
        table = dict(rows)
        edits = [k + " " + v + " обновлено" for k, v in rows[32:64]]
        srv.docs.update(zip(edits, post(model.port_full, edits), strict=True))
        step = 0.110
        total = 32 * cycles
        if persistent:
            queries = post(model.port_full, [q for _, q in CASES])

        def measure(binary, mode):
            shutil.copytree(seed, storage)
            srv.asked.clear()
            srv.seen.clear()
            barrier = Barrier(5, timeout=10)
            out = dict(mode=mode, cycles=cycles, step_ms=110, samples=[])
            if overload:
                release = Event()

                class Held(list):
                    def extend(self, texts):
                        super().extend(texts)
                        require(release.wait(20), "index backlog barrier timed out")

                srv.seen = Held()

                def resume():
                    with closing(sqlite3.connect(dbfile, uri=True)) as db:
                        out["backlog"] = dict(db.execute(
                            "SELECT status,count(*) FROM memory_index_jobs GROUP BY status"
                        ))
                    out["held_documents"] = len(srv.seen)
                    release.set()

                wave = Barrier(4, action=resume, timeout=15)

            with serve(binary, 768) as rp, sampling(rp) as sample:
                initial = usage(rp, children=True)
                with personal(state, id=uid) as sock:
                    pid = listing(state)[uid]["pid"]
                    require(not loaded(pid), "eager startup")

                    def issue(seq, due, name, **args):
                        if observe:
                            return measured(seq, due, sock, name, **args)
                        return call(sock, name, **args)

                    def writer(lane):
                        name = names[lane // 2]
                        live, deleted, times = {}, [], []
                        with closing(sqlite3.connect(dbfile, uri=True)) as db:
                            barrier.wait()
                            start = perf_counter()
                            for n in range(total):
                                slot = n % 8
                                phase = (n // 8) % 4
                                k, v = rows[32 + lane * 8 + slot]
                                # Keep half the last generation, with modified values.
                                delete = phase == 3 and (n < total - 8 or slot < 4)
                                if phase in (1, 3):
                                    v += " обновлено"
                                sleep(max(0, start + n * step - perf_counter()))
                                t = perf_counter()
                                if delete:
                                    mid, _ = live.pop(k)
                                    issue(n*5+lane+1, start+n*step, "delete_memory", memory_id=mid)
                                    deleted.append(mid)
                                else:
                                    issue(
                                        n*5+lane+1, start+n*step,
                                        "save_memory",
                                        collection=name,
                                        key=k,
                                        value=v,
                                        room="memory",
                                        hall="fact",
                                    )
                                times.append(
                                    (
                                        "delete" if delete else "update" if phase else "insert",
                                        (perf_counter() - t) * 1000,
                                    )
                                )
                                row = db.execute(
                                    "SELECT id,value FROM memories WHERE collection_name=? AND key=? AND owner_id=''",
                                    (name, k),
                                ).fetchone()
                                if delete:
                                    require(row is None, "SQL deletion failed")
                                else:
                                    require(
                                        row and row[1] == v and row[0] not in deleted,
                                        "SQL value or reused ID",
                                    )
                                    require(not phase or live[k][0] == row[0], "ID changed on update")
                                    live[k] = row
                                if overload and n == 23:  # A, B and restored A have all committed
                                    wave.wait()
                        return name, times, live, deleted

                    meter = observe(pid, model.pid, out) if observe else nullcontext()
                    with meter as measured, ThreadPoolExecutor(4) as pool:
                        tasks = [pool.submit(writer, i) for i in range(4)]
                        reads, hits, ranks = [], [], []
                        m0 = usage(model.pid) if model.pid else None
                        cpu0 = usage(pid)["cpu_s"]
                        barrier.wait()
                        t0 = perf_counter()
                        for n in range(total):
                            for task in tasks:
                                if task.done():
                                    task.result()
                            i = n % 32
                            sleep(max(0, t0 + n * step - perf_counter()))
                            t = perf_counter()
                            result = issue(n*5+5, t0+n*step, "recall_memory", collection="local", query=CASES[i][1])[
                                "results"
                            ]
                            reads.append((perf_counter() - t) * 1000)
                            require(
                                result
                                and all(
                                    h["id"] == "local" + h["key"] and h["value"] == table[h["key"]]
                                    for h in result
                                ),
                                "wrong read",
                            )
                            keys = [h["key"] for h in result]
                            hits.append(keys)
                            ranks.append(rank(keys, f"m{i:02}"))
                            if i == 31:
                                require(hits[-32:] == hits[:32], "rank drift")
                                u = usage(pid)
                                out["samples"].append(
                                    [
                                        round(perf_counter() - t0, 2),
                                        round(u["rss"] / MIB, 2),
                                        round(u["cpu_s"], 3),
                                    ]
                                )
                                if len(out["samples"]) % 10 == 0:
                                    print(mode, out["samples"][-1], flush=True)
                        streams = [f.result() for f in tasks]
                    with closing(sqlite3.connect(dbfile, uri=True)) as db:
                        wait_for(
                            lambda: not db.execute(
                                "SELECT 1 FROM memory_index_jobs WHERE status!='completed' LIMIT 1"
                            ).fetchone()
                        )
                        jobs, attempts = db.execute(
                            "SELECT count(*),sum(attempts) FROM memory_index_jobs"
                        ).fetchone()
                        require(jobs == 3 * total - 16, (jobs, attempts))
                        if overload:
                            retired, invalid = db.execute(
                                """SELECT count(*), count(*) FILTER (WHERE operation!='upsert_vector'
                                OR EXISTS(SELECT 1 FROM memories m WHERE m.id=j.memory_id))
                                FROM memory_index_jobs j WHERE attempts=0"""
                            ).fetchone()
                            require(not invalid and attempts + retired >= jobs, "unclaimed live work")
                            out["retired_without_claim"] = retired
                        else:
                            require(attempts == jobs, "claim attempts")
                    elapsed = perf_counter() - t0
                    u = usage(pid)
                    out.update(
                        elapsed_s=round(elapsed, 3),
                        cpu_s=round(u["cpu_s"], 3),
                        rss_mib=round(u["rss"] / MIB, 2),
                        load_cpu_s=round(u["cpu_s"] - cpu0, 3),
                        model_cpu_s=round(usage(model.pid)["cpu_s"] - m0["cpu_s"], 3) if m0 else None,
                        questions=len(srv.asked),
                        documents=len(srv.seen),
                        jobs=jobs,
                        attempts=attempts,
                        quality=metrics(ranks[:32]),
                        top10=hashlib.sha256(json.dumps(hits[:32]).encode()).hexdigest(),
                        read=latency(reads),
                    )
                    inputs = Counter()
                    for i, (k, v) in enumerate(rows[32:64]):
                        inputs[k + " " + v] = 2 * cycles
                        inputs[edits[i]] = cycles + int(i % 8 >= 4)
                    actual = Counter(srv.seen)
                    if overload:
                        out["not_sent"] = (inputs - actual).total()
                        held = out["held_documents"]
                        require(held in (1, 2), "missing blocked indexer")
                        # A restored by a transaction re-arms the in-flight jobs.
                        require(out["backlog"] in ({"running": held, "pending": 64-held}, {"pending": 64}), out["backlog"])
                        require(srv.asked == [q for _, q in CASES] * cycles, "query inputs")
                    require(
                        actual <= inputs if overload else actual == inputs,
                        f"model inputs: missing {(inputs - actual).total()}, extra {(actual - inputs).total()}",
                    )
                    require(
                        loaded(pid) == ["_memories_local", "_memories_mix0", "_memories_mix1"],
                        "unexpected active set",
                    )
                    close = perf_counter()
                out.update(
                    close_ms=round((perf_counter() - close) * 1000, 2),
                    peak_mib=round(sample["rss"] / MIB, 2),
                    tree_cpu_s=round(usage(rp, children=True)["cpu_s"] - initial["cpu_s"], 3),
                )
                operations = [op for _, times, _, _ in streams for op in times]
                for kind in ("write", "insert", "update", "delete"):
                    times = [t for label, t in operations if kind == "write" or label == kind]
                    out[kind] = dict(
                        n=len(times),
                        maximum_ms=round(max(times), 2),
                        over20=sum(t > 20 for t in times),
                        **latency(times),
                    )
                out["wal_bytes"], out["retained_deletes"], out["nodes"] = {}, {}, {}
                expected = {}
                for name in names:
                    live = {
                        mid: (k, v)
                        for col, _, items, _ in streams
                        if col == name
                        for k, (mid, v) in items.items()
                    }
                    deleted = [ids for col, _, _, ids in streams if col == name]
                    distinct = {mid for lane in deleted for mid in lane}
                    require(len(distinct) == total // 2 - 8 and len(live) == 8, "incarnation count")
                    if persistent:
                        live.update({name + k: (k, v) for k, v in rows[:32]})
                    directory = storage / "data/personal/collections" / ("_memories_" + name)
                    out["wal_bytes"][name], out["retained_deletes"][name], out["nodes"][name] = verify_log(
                        directory, name, live, deleted, srv.docs, persistent, overload
                    )
                    if overload:
                        with closing(sqlite3.connect(dbfile, uri=True)) as db:
                            rows_sql = db.execute(
                                "SELECT id,key,value FROM memories WHERE collection_name=? AND owner_id=''",
                                (name,),
                            )
                            require({mid: (k, v) for mid, k, v in rows_sql} == live, "SQL inventory")
                    expected[name] = live
                with personal(state, id=uid) as sock:
                    t = perf_counter()
                    for name, live in expected.items():
                        rows_found = api(
                            sock,
                            "search",
                            dict(
                                collection="_memories_" + name,
                                vector=list(srv.docs[edits[0]]),
                                k=max(32, len(live)),
                            ),
                        )["results"]
                        require(
                            {h["id"]: (h["metadata"]["key"], h["metadata"]["value"]) for h in rows_found}
                            == live,
                            "wrong vectors on reopen",
                        )
                    out["reopen_ms"] = round((perf_counter() - t) * 1000, 2)
                    if persistent:
                        labeled, overlap = [], []
                        for name, live in expected.items():
                            for i, q in enumerate(queries):
                                hits = api(
                                    sock, "search", dict(collection="_memories_" + name, vector=q, k=5)
                                )["results"]
                                want = sorted(
                                    live,
                                    key=lambda mid: math.sumprod(q, srv.docs[" ".join(live[mid])]),
                                    reverse=True,
                                )[:5]
                                got = [h["id"] for h in hits]
                                overlap.append(len(set(want) & set(got)))
                                labeled.append(rank(got, name + f"m{i:02}"))
                        out["live_recall5"] = sum(overlap) / (5 * len(overlap))
                        out["live_labeled"] = metrics(labeled)
                require(len(srv.seen) == out["documents"], "new model calls after reopen")
            print(mode, out["write"], out["delete"], out["nodes"], out["close_ms"], flush=True)
            shutil.rmtree(storage)
            return out

        return [measure(binary, label) for binary, label in modes]


def mixed(root, before, after, weights, cache, cycles=52, persistent=False, observe=None, *, fresh=False, overload=False):
    modes = [(before, "before"), (after, "after")]
    args = before, after, weights, cache, cycles, persistent, observe
    if fresh:
        # Give each worker a new project, registry, proxy and model process.
        runs = []
        for mode in modes:
            with tempfile.TemporaryDirectory(dir=root) as tmp:
                runs.extend(_mixed_runs(Path(tmp), *args, [mode], overload))
    else:
        runs = _mixed_runs(root, *args, modes, overload)
    require(runs[0]["top10"] == runs[1]["top10"], "changed top10")
    if persistent:
        require(runs[0]["live_labeled"] == runs[1]["live_labeled"], "changed live ranks")
        require(all(r["live_recall5"] == 1 for r in runs), "divergence from exact top five")
        require(all(40 <= n < 40 + 512 for n in runs[1]["nodes"].values()), "stale node budget")
    return runs


def report(root, before, after, weights, cache, path, cycles=52, persistent=False, observe=None, *, fresh=False, overload=False):
    result = dict(
        encoder=json.loads((cache / "build.json").read_text()),
        persistent=persistent,
        runs=mixed(root, before, after, weights, cache, cycles, persistent, observe, fresh=fresh, overload=overload),
    )
    for label, src in (
        ("before", before),
        ("after", after),
        ("stand", Path(__file__)),
        ("fixture", Path(__file__).with_name("project_personal_lazy.py")),
    ):
        with src.open("rb") as f:
            result[label + "_sha256"] = hashlib.file_digest(f, "sha256").hexdigest()
    with path.open("x") as f:
        json.dump(result, f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    before, after, weights = [Path(p).resolve(strict=True) for p in sys.argv[1:4]]
    with tempfile.TemporaryDirectory(prefix="lv-mix-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        precompute(root, weights, N)
        report(
            root, before, after, weights, root, Path(sys.argv[4]), persistent=sys.argv[5:] == ["--persistent"]
        )
