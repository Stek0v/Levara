"""Run Personal against a real local embedding model on the chosen volume."""

from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import hashlib
import json
import math
from pathlib import Path
import sqlite3
import sys
import tempfile
from time import perf_counter, sleep

from project_idle import usage
from project_personal_integrity import (
    api,
    call,
    listing,
    personal,
    process,
    require,
    wait_for,
)
from project_personal_lazy import latency
from project_personal_mixed import verify_log
from project_personal_semantic import CASES, SHA, encoder, metrics, rank


def run(root, binary, model, seconds):
    project, state = root / "project", root / "state"
    project.mkdir()
    storage = project / ".levara"
    path = storage / "data/levara.db"
    args = [
        binary,
        "personal",
        "serve",
        "-state",
        state,
        "-embed-model",
        model.name,
        "-embed-dim",
        "768",
        "-embed-endpoint",
        f"http://127.0.0.1:{model.server_port}/v1/embeddings",
    ]

    def connect():
        return closing(
            sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=30)
        )

    def pending(db):
        counts = dict(
            db.execute("SELECT status,count(*) FROM memory_index_jobs GROUP BY status")
        )
        require(set(counts) <= {"completed", "running", "pending"}, counts)
        return counts.get("running", 0) + counts.get("pending", 0)

    def drain(db):
        deadline = perf_counter() + 240
        while pending(db):
            require(perf_counter() < deadline, "queue stalled")
            sleep(0.1)

    def save(col, key, value):
        call(
            sock,
            "save_memory",
            collection=col,
            key=key,
            value=value,
            room="memory",
            hall="fact",
        )

    def writer(lane):
        live, removed, times = {}, [], []
        with connect() as db:
            for n in range(seconds * 8):
                idx = lane * 8 + n % 8
                key = f"w{idx:02}"
                phase = n // 8 % 4
                delete = phase == 3 and (n < seconds * 8 - 8 or idx % 8 < 4)
                value = CASES[idx][0] + (" обновлено" if phase % 2 else "")
                due = start + n / 8
                sleep(max(0, due - perf_counter()))
                begin = perf_counter()
                if delete:
                    mid, _ = live.pop(key)
                    call(sock, "delete_memory", memory_id=mid)
                    removed.append(mid)
                else:
                    save("other", key, value)
                end = perf_counter()
                times.append(
                    (
                        "delete" if delete else "update" if phase else "insert",
                        (end - begin) * 1000,
                        (end - due) * 1000,
                    )
                )
                row = db.execute(
                    "SELECT id,value FROM memories WHERE key=? AND collection_name='other' AND owner_id=''",
                    (key,),
                ).fetchone()
                if delete:
                    require(row is None, "failed deletion")
                else:
                    require(row and row[1] == value, "wrong committed value")
                    live[key] = row
        return live, removed, times

    with process(args, root, {"HOME": str(root)}) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, project=str(project)) as sock, connect() as db:
            uid, info = next(iter(listing(state).items()))
            pids = dict(worker=info["pid"], model=model.pid, registry=registry.pid)
            model.batches, model.query_ms = [], []
            seed = perf_counter()
            for i, (doc, _) in enumerate(CASES):
                save("local", f"m{i:02}", doc)
            drain(db)
            seed_s = perf_counter() - seed
            seed_batches = Counter(model.batches)
            model.batches = []
            require(
                Counter(model.calls)
                == Counter(f"m{i:02} " + d for i, (d, _) in enumerate(CASES)),
                "warmup",
            )
            initial = {k: usage(v) for k, v in pids.items()}
            peaks = {k: 0 for k in pids}

            def sample():
                for k, v in pids.items():
                    peaks[k] = max(peaks[k], usage(v)["rss"])

            reads, ranks, queue = [], [], []
            model.query_ms = []
            wal = path.with_name(path.name + "-wal")
            peak_wal = 0
            start = perf_counter()
            with ThreadPoolExecutor(4) as pool:
                tasks = [pool.submit(writer, i) for i in range(4)]
                for n in range(seconds):
                    sleep(max(0, start + n - perf_counter()))
                    i = n % 32
                    t = perf_counter()
                    hits = call(
                        sock, "recall_memory", collection="local", query=CASES[i][1]
                    )["results"]
                    reads.append((perf_counter() - t) * 1000)
                    require(
                        len(model.query_ms) == n + 1,
                        "expected one model call per search",
                    )
                    require(
                        hits
                        and all(
                            h["value"] == CASES[int(h["key"][1:])][0] for h in hits
                        ),
                        "stale hit",
                    )
                    ranks.append(rank([h["key"] for h in hits], f"m{i:02}"))
                    queue.append(pending(db))
                    sample()
                    peak_wal = max(peak_wal, wal.stat().st_size)
                    if n % 32 == 31:
                        print(
                            n + 1,
                            queue[-1],
                            len(model.calls),
                            file=sys.stderr,
                            flush=True,
                        )
                streams = [t.result() for t in tasks]
            busy = perf_counter() - start
            drain(db)
            sample()
            elapsed = perf_counter() - start
            end = {k: usage(v) for k, v in pids.items()}
            jobs, attempts, unclaimed = db.execute(
                "SELECT count(*),sum(attempts),sum(attempts=0) FROM memory_index_jobs"
            ).fetchone()
            require(jobs == seconds * 24 + 16, jobs)
            require(
                not db.execute(
                    """SELECT 1 FROM memory_index_jobs j WHERE attempts=0 AND
                    (operation!='upsert_vector' OR EXISTS(
                        SELECT 1 FROM memories m WHERE m.id=j.memory_id)) LIMIT 1"""
                ).fetchone(),
                "unclaimed live publication or delete",
            )
            require(
                db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "sqlite"
            )
            live = {
                mid: (key, value)
                for items, _, _ in streams
                for key, (mid, value) in items.items()
            }
            require(
                len(live) == 16
                and {
                    mid: (k, v)
                    for mid, k, v in db.execute(
                        "SELECT id,key,value FROM memories WHERE collection_name='other'"
                    )
                }
                == live,
                "SQL inventory",
            )
            local = {
                mid: (k, v)
                for mid, k, v in db.execute(
                    "SELECT id,key,value FROM memories WHERE collection_name='local'"
                )
            }
            require(
                dict(local.values())
                == {f"m{i:02}": doc for i, (doc, _) in enumerate(CASES)},
                "source",
            )
            require(
                [q for q in model.calls if q in {q for _, q in CASES}]
                == [CASES[i % 32][1] for i in range(seconds)],
                "missing inference",
            )
            calls = len(model.calls)
            close = perf_counter()
        close_ms = 1000 * (perf_counter() - close)
        for col, expected in [("local", local), ("other", live)]:
            directory = storage / "data/personal/collections" / ("_memories_" + col)
            verify_log(
                directory,
                col,
                expected,
                [d for _, d, _ in streams],
                model.full,
                True,
                True,
            )
        exact = 0
        with personal(state, id=uid) as sock:
            for col, expected in [("local", local), ("other", live)]:
                docs = {
                    mid: model.full[k + " " + v] for mid, (k, v) in expected.items()
                }
                # Inventory once per collection. Repeating the full scan for
                # every question needlessly exhausts the API request budget.
                results = api(
                    sock,
                    "search",
                    dict(
                        collection="_memories_" + col,
                        vector=model.full[CASES[0][1]],
                        k=40,
                    ),
                )["results"]
                require(
                    {
                        h["id"]: (h["metadata"]["key"], h["metadata"]["value"])
                        for h in results
                    }
                    == expected,
                    "reopen",
                )
                for _, q in CASES:
                    vec = model.full[q]
                    top = sorted(
                        docs, key=lambda mid: math.sumprod(vec, docs[mid]), reverse=True
                    )[:5]
                    five = api(
                        sock,
                        "search",
                        dict(collection="_memories_" + col, vector=vec, k=5),
                    )["results"]
                    exact += len(set(top) & {h["id"] for h in five})
            require(exact == 320, exact)
        require(len(model.calls) == calls, "unexpected re-embedding on reopen")

        def stats(values):
            return dict(n=len(values), **latency(values), max_ms=round(max(values), 2))

        # Searches are serial. Subtract each request's own provider call
        # before computing percentiles, never one percentile from another.
        residual = [t - m for t, m in zip(reads, model.query_ms, strict=True)]
        require(min(residual) >= 0, "model call outside search interval")
        times = [t for _, _, ts in streams for t in ts]
        require(sum(model.batches) == calls - 32 - seconds, "document accounting")
        return dict(
            model=model.name,
            mode=model.mode,
            seed_s=round(seed_s, 3),
            seed_batches=seed_batches,
            batches=Counter(model.batches),
            seconds=seconds,
            busy_s=round(busy, 3),
            elapsed_s=round(elapsed, 3),
            close_ms=round(close_ms, 2),
            jobs=jobs,
            attempts=attempts,
            unclaimed=unclaimed,
            backlog_max=max(queue),
            backlog_last=queue[-1],
            queries=seconds,
            documents=calls - 32 - seconds,
            peak_sql_wal_bytes=peak_wal,
            cpu_s={
                k: round(end[k]["cpu_s"] - v["cpu_s"], 3) for k, v in initial.items()
            },
            sampled_peak_mib={k: round(v / 2**20, 2) for k, v in peaks.items()},
            write_mib=round(
                (end["worker"]["written"] - initial["worker"]["written"]) / 2**20, 2
            ),
            read=stats(reads),
            provider=stats(model.query_ms),
            residual=stats(residual),
            provider_share=round(sum(model.query_ms) / sum(reads), 5),
            read_provider_ms=[
                [round(t, 3), round(m, 3)]
                for t, m in zip(reads, model.query_ms, strict=True)
            ],
            write=stats([t for _, t, _ in times]),
            scheduled_write=stats([t for _, _, t in times]),
            by_op={
                op: stats([t for label, t, _ in times if label == op])
                for op in ("insert", "update", "delete")
            },
            recall5=metrics(ranks)["recall5"],
            exact_hits=exact,
            verified_ids=len(local) + len(live),
        )


if __name__ == "__main__":
    binary, weights, work = map(Path.resolve, map(Path, sys.argv[1:4]))
    seconds = int(sys.argv[4])
    require(seconds >= 32 and seconds % 32 == 0, "multiple of 32 seconds required")
    mode = sys.argv[5] if len(sys.argv) > 5 else "gemma"
    require(mode in ("gemma", "e5", "e5-legacy"), "unknown encoder")
    sha = (
        SHA
        if mode == "gemma"
        else "548c31b068947aa26b86c8bbfc1f2fabe5233f6d0e1241319832b20a01e5968a"
    )
    with weights.open("rb") as f:
        require(hashlib.file_digest(f, "sha256").hexdigest() == sha, "unexpected GGUF")
    with (
        tempfile.TemporaryDirectory(dir=work) as tmp,
        encoder(Path(tmp), weights, mode) as model,
    ):
        data = run(Path(tmp), binary, model, seconds)
    data.update(
        gguf_sha256=sha,
        server_sha256=hashlib.sha256(binary.read_bytes()).hexdigest(),
        stand_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
        adapter_sha256=hashlib.sha256(
            Path(__file__).with_name("project_personal_semantic.py").read_bytes()
        ).hexdigest(),
    )
    print(json.dumps(data))
