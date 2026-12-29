#!/usr/bin/env python3
"""Compare Personal migrations and project activation on macOS, using only private fixtures."""

from collections import Counter
from contextlib import closing, contextmanager
import hashlib
import json
import math
import os
from pathlib import Path
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
from threading import Event, Thread
from time import perf_counter, sleep

from project_idle import usage
from project_personal_first_open import sampling
from project_personal_integrity import (
    api,
    call,
    listing,
    personal,
    process,
    require,
    wait_for,
)
from project_personal_migration import (
    CASES,
    MODEL,
    TARGET,
    metrics,
    rank,
    precompute,
    replay_encoder,
    short,
    tree,
)

SIZES = [4096, 8192, 16384]
MIB = 2**20


def limited_binary(root):
    # Only the constrained worker needs an overlay now that Personal exposes the timeout.
    src = Path("cmd/server/personal_process.go").resolve()
    patch = root / "personal_process.go"
    code = src.read_text()
    token = '"DB_PROVIDER=sqlite",'
    require(code.count(token) == 1, "worker environment changed")
    code = code.replace(token, token + ' "GOMEMLIMIT=96MiB",')
    patch.write_text(code)
    overlay = root / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(src): str(patch)}}))
    out = root / "lazy"
    subprocess.run(["go", "build", "-overlay", overlay, "-o", out, "./cmd/server"], check=True)
    return out


def migrate(cmd, root, env, cutoff):
    # Darwin does not enforce RSS via RLIMIT_RSS. Observe only this child.
    start = perf_counter()
    with (
        tempfile.TemporaryFile(dir=root) as stdout,
        tempfile.TemporaryFile(dir=root) as stderr,
        subprocess.Popen(cmd, cwd=root, env=env, stdout=stdout, stderr=stderr) as p,
    ):
        stop = Event()
        crossed = Event()

        def watch():
            while not stop.wait(0.005):
                try:
                    if usage(p.pid)["rss"] > cutoff * MIB:
                        crossed.set()
                        os.kill(p.pid, signal.SIGKILL)
                        return
                except OSError:
                    return

        monitor = Thread(target=watch)
        monitor.start()
        try:
            _, status, ru = os.wait4(p.pid, 0)
            p.returncode = os.waitstatus_to_exitcode(status)
        finally:
            stop.set()
            monitor.join()
        result = dict(
            elapsed_s=round(perf_counter() - start, 3),
            cpu_s=round(ru.ru_utime + ru.ru_stime, 3),
            peak_mib=round(ru.ru_maxrss / MIB, 2),
            watchdog_mib=cutoff,
            killed=crossed.is_set(),
        )
        if crossed.is_set():
            require(p.returncode == -signal.SIGKILL, "unexpected watchdog exit")
            return result, None
        stdout.seek(0)
        stderr.seek(0)
        require(
            p.returncode == 0 and ru.ru_maxrss <= cutoff * MIB,
            (result, stderr.read(500)),
        )
        return result, json.load(stdout)


def loaded(pid):
    if sys.platform == "linux":
        files = []
        for fd in Path(f"/proc/{pid}/fd").iterdir():
            try:
                files.append(os.readlink(fd))
            except FileNotFoundError:
                continue  # Closed between listing and readlink.
    else:
        files = subprocess.check_output(["lsof", "-nP", "-p", str(pid), "-Fn"], text=True).splitlines()
    return sorted(
        {
            Path(f).parent.name
            for f in files
            if f.endswith("/meta.bin.wal") and "/_memories_" in f
        }
    )


def run(root, before, after, weights, cache, sizes=SIZES, reverse=False, limited=None):
    with replay_encoder(root, weights, cache, sizes) as (model, srv, rows):
        state, project = root / "state", root / "project"
        project.mkdir()
        storage = project / ".levara"
        data = storage / "data"
        collections = data / "personal/collections"
        env = {"HOME": str(root)}
        sets = {f"c{j}": rows[:n] for j, n in enumerate(sizes)}
        expected = Counter(k + " " + v for items in sets.values() for k, v in items)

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
        def registry(binary, dim, on_demand=False):
            args = (
                []
                if binary == before
                else ["-project-idle-timeout=4s" if on_demand else "-project-idle-timeout=0"]
            )
            with process([binary, "personal", "serve", *flags(dim), *args], root, env) as proc:
                wait_for(lambda: (state / "registry.sock").is_socket())
                yield proc.pid

        ids = {}
        with registry(before, 128), personal(state, project=str(project)) as sock:
            uid = next(iter(listing(state)))
            for name, items in sets.items():
                # Same keys across collections, distinct IDs. Vary WAL order.
                ids[name] = {
                    k: f"{name}-{(i * (1 if name == 'c0' else 7919)) % len(items):06}"
                    for i, (k, _) in enumerate(items)
                }
                for pos in range(0, len(items), 512):
                    records = [
                        dict(
                            id=ids[name][k],
                            vector=short(srv.docs[k + " " + v]),
                            metadata=dict(
                                memory_id=ids[name][k],
                                key=k,
                                value=v,
                                type="fact",
                                owner_id="",
                                collection=name,
                            ),
                        )
                        for k, v in items[pos : pos + 512]
                    ]
                    require(
                        api(
                            sock,
                            "batch_insert",
                            dict(collection="_memories_" + name, records=records),
                        )["inserted"]
                        == len(records),
                        "seed",
                    )
        with closing(sqlite3.connect((data / "levara.db").as_uri() + "?mode=rw", uri=True)) as db:
            db.executemany(
                """INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
               VALUES(?,?,?,'fact','',?,'memory','fact','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
                ((ids[n][k], k, v, n) for n, items in sets.items() for k, v in items),
            )
            db.commit()
        original = tree(data)
        seed = root / "seed"
        storage.rename(seed)
        print("seed", sizes, flush=True)

        def measure(binary, on_demand):
            out = {}
            srv.asked.clear()
            with registry(binary, 768, on_demand) as rp:
                with sampling(rp) as sample:
                    t = perf_counter()
                    with personal(state, id=uid) as sock:
                        out["open_ms"] = round((perf_counter() - t) * 1000, 2)
                        pid = listing(state)[uid]["pid"]
                        start = usage(pid)
                        require(sample["pid"] == pid, "missing process")
                        out.update(
                            open_cpu_s=round(start["cpu_s"], 3),
                            ready_mib=round(start["rss"] / MIB, 2),
                            peak_open_mib=round(max(sample["rss"], start["rss"]) / MIB, 2),
                            ready_files=loaded(pid),
                        )
                        out["reads"] = {}
                        for name, items in sets.items():
                            if limited and out["reads"]:
                                sleep(9)
                                require(not loaded(pid), "previous collection still open")
                            table = dict(items)
                            ranks, times, lists = [], [], []
                            u = usage(pid)
                            encoder0 = usage(model.pid)
                            for i, (_, query) in enumerate(CASES):
                                t = perf_counter()
                                hits = (
                                    call(
                                        sock,
                                        "recall_memory",
                                        collection=name,
                                        query=query,
                                    )["results"]
                                    or []
                                )
                                times.append((perf_counter() - t) * 1000)
                                require(
                                    hits
                                    and all(
                                        ids[name][h["key"]] == h["id"] and table[h["key"]] == h["value"]
                                        for h in hits
                                    ),
                                    "cross-collection or stale result",
                                )
                                keys = [h["key"] for h in hits]
                                lists.append(keys)
                                ranks.append(rank(keys, f"m{i:02}"))
                            end = usage(pid)
                            out["reads"][name] = dict(
                                quality=metrics(ranks),
                                top10=hashlib.sha256(json.dumps(lists).encode()).hexdigest(),
                                cpu_s=round(end["cpu_s"] - u["cpu_s"], 3),
                                model_cpu_s=round(usage(model.pid)["cpu_s"] - encoder0["cpu_s"], 3),
                                rss_mib=round(end["rss"] / MIB, 2),
                                first_ms=round(times[0], 2),
                                files=loaded(pid),
                                **{
                                    f"p{p}_ms": round(
                                        sorted(times)[math.ceil(p * len(times) / 100) - 1],
                                        2,
                                    )
                                    for p in (50, 95, 99)
                                },
                            )
                        require(
                            srv.asked == [q for _, q in CASES] * len(sets),
                            "missing query inference",
                        )
                        out["peak_mib"] = round(sample["rss"] / MIB, 2)
                        if on_demand:
                            sleep(9)
                            out.update(
                                idle_files=loaded(pid),
                                idle_mib=round(usage(pid)["rss"] / MIB, 2),
                            )
                            require(
                                not out["ready_files"] and not out["idle_files"],
                                "lazy lifecycle",
                            )
                            t = perf_counter()
                            hits = call(
                                sock,
                                "recall_memory",
                                collection="c0",
                                query=CASES[0][1],
                            )["results"]
                            out["after_idle_ms"] = round((perf_counter() - t) * 1000, 2)
                            require(hits and loaded(pid) == ["_memories_c0"], "lazy reopen")
            return out

        runs = []

        def attempt(label, binary, limit, cutoff):
            shutil.copytree(seed, storage)
            srv.seen.clear()
            cmd = [binary, "personal", "migrate", "-id", uid, *flags(768)]
            cli_env = env if not limit else dict(env, GOMEMLIMIT=f"{limit}MiB")
            cost, receipt = migrate(cmd, root, cli_env, cutoff)
            print(label, cost, flush=True)
            result = dict(label=label, go_limit_mib=limit, migration=cost)
            if receipt is None:
                require(tree(data) == original, "partial switch")
                result["source_unchanged"] = True
            else:
                require(
                    receipt["collections"] == {k: len(v) for k, v in sets.items()}
                    and tree(Path(receipt["backup"])) == original,
                    "bad backup",
                )
                require(Counter(srv.seen) == expected, "input mismatch")
                result["wal"] = {
                    n: hashlib.sha256(
                        (collections / ("_memories_" + n) / "meta.bin.wal").read_bytes()
                    ).hexdigest()
                    for n in sets
                }
                snapshots = [collections / ("_memories_" + n) / "hnsw.snapshot" for n in sets]
                stamps = [(p.stat().st_ino, p.stat().st_mtime_ns) for p in snapshots]
                modes = [("worker", binary)]
                if limited:
                    modes = [("spaced", after), ("spaced_low", limited)]
                elif label == "after":
                    modes.append(("lazy", after))
                for mode, exe in reversed(modes) if reverse else modes:
                    result[mode] = measure(exe, mode != "worker")
                require(
                    stamps == [(p.stat().st_ino, p.stat().st_mtime_ns) for p in snapshots],
                    "rebuilt snapshot",
                )
            runs.append(result)
            shutil.rmtree(storage)

        if limited:
            attempt("after", after, 64, 128)
            require("spaced_low" in runs[0], "migration exceeded cap")
            return runs[0]

        shutil.copytree(seed, storage)
        rejected = subprocess.run(
            [
                after,
                "personal",
                "migrate",
                "-memory-mib",
                "16",
                "-id",
                uid,
                *flags(768),
            ],
            cwd=root,
            env=env,
            capture_output=True,
            timeout=60,
        )
        require(
            rejected.returncode
            and b"graph budget" in rejected.stderr
            and not srv.seen
            and tree(data) == original,
            "early refusal",
        )
        shutil.rmtree(storage)
        cases = [
            ("before", before, None, 512),
            ("before_low", before, 64, 128),
            ("after_low", after, 64, 128),
            ("after", after, None, 128),
        ]
        for case in reversed(cases) if reverse else cases:
            attempt(*case)
        shutil.copytree(seed, storage)
        abort, _ = migrate([after, "personal", "migrate", "-id", uid, *flags(768)], root, env, 48)
        require(
            abort["killed"] and tree(data) == original,
            "watchdog did not preserve source",
        )
        return dict(sizes=sizes, early_refusal=True, abort_source_unchanged=abort, runs=runs)


def verify(result):
    runs = result["forward"]["runs"] + result["reverse"]["runs"] + [result["spaced"]]
    ref = next(r for r in runs if r["label"] == "before")
    for r in runs:
        if r["migration"]["killed"]:
            require(r["label"] == "before_low" and r["source_unchanged"], "migration exceeded cap")
            continue
        require(r["wal"] == ref["wal"], "WAL mismatch")
        for mode in ("worker", "lazy", "spaced", "spaced_low"):
            if mode not in r:
                continue
            for n, queries in ref["worker"]["reads"].items():
                q = r[mode]["reads"][n]
                require(q["top10"] == queries["top10"], "rank mismatch")
                if mode.startswith("spaced"):
                    require(q["files"] == ["_memories_" + n], "wrong active collection")


if __name__ == "__main__":
    before, after, weights = [Path(x).resolve(strict=True) for x in sys.argv[1:4]]
    with tempfile.TemporaryDirectory(prefix="lv-ram-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        precompute(root, weights, max(SIZES))
        result = {"encoder": json.loads((root / "build.json").read_text())}
        for order in ("forward", "reverse"):
            work = root / order
            work.mkdir()
            result[order] = run(work, before, after, weights, root, reverse=order == "reverse")
        work = root / "spaced"
        work.mkdir()
        result["spaced"] = run(work, before, after, weights, root, limited=limited_binary(work))
        verify(result)
        with Path(sys.argv[4]).open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
