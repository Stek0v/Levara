"""Measure both real retrieval sets in Personal while four clients update a third collection."""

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
from project_personal_corpus import E5_SHA
import project_personal_semantic as semantic


def sha(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def measure(root, binary, model, corpus, refine=""):
    project, state = root / "project", root / "state"
    project.mkdir()
    storage = project / ".levara/data"
    dbfile = (storage / "levara.db").as_uri() + "?mode=ro"
    args = [
        binary,
        "personal",
        "serve",
        "-state",
        state,
        "-embed-model",
        model.name,
        "-embed-endpoint",
        f"http://127.0.0.1:{model.server_port}/v1/embeddings",
    ]
    records, queries = corpus["records"], corpus["questions"]
    semantic.QUESTIONS = {q for _, _, q, _ in queries}
    require(
        len(semantic.QUESTIONS) == len(queries) == 96, "duplicate or missing question"
    )
    model.query_ms, model.batches = [], []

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

    def counts():
        statuses = dict(
            db.execute("SELECT status,count(*) FROM memory_index_jobs GROUP BY status")
        )
        require(set(statuses) <= {"completed", "pending", "running"}, statuses)
        return statuses.get("pending", 0) + statuses.get("running", 0)

    def start_phase():
        nonlocal start, initial, peaks
        initial = {k: usage(v)["cpu_s"] for k, v in pids.items()}
        peaks = {k: 0 for k in pids}
        start = perf_counter()

    def sample():
        for k, v in pids.items():
            peaks[k] = max(peaks[k], usage(v)["rss"])

    def finish_phase():
        busy = perf_counter() - start
        report = 0
        while pending := counts():
            sample()
            elapsed = perf_counter() - start
            if elapsed >= report:
                print(
                    round(elapsed, 1),
                    pending,
                    len(model.calls),
                    file=sys.stderr,
                    flush=True,
                )
                report = elapsed + 30
            require(elapsed < 2400, "stalled index")
            sleep(0.2)
        sample()
        elapsed = perf_counter() - start
        cpu = {k: round(usage(v)["cpu_s"] - initial[k], 3) for k, v in pids.items()}
        return dict(
            elapsed_s=round(elapsed, 3),
            drain_s=round(elapsed - busy, 3),
            cpu_s=cpu,
            cpu_pct=round(100 * sum(cpu.values()) / elapsed, 2),
            rss_mib={k: round(v / 2**20, 2) for k, v in peaks.items()},
        )

    def writer(lane):
        times = []
        expected = {}
        with closing(sqlite3.connect(dbfile, uri=True, timeout=30)) as check:
            for n in range(8 * len(queries)):
                i = lane * 8 + n % 8
                key = f"w{i:02}"
                value = records["memory"][f"m{i + 32 * (n // 8 % 2):02}"]
                due = start + n / 8
                sleep(max(0, due - perf_counter()))
                begin = perf_counter()
                save("other", key, value)
                end = perf_counter()
                times.append(((end - begin) * 1000, (end - due) * 1000))
                row = check.execute(
                    "SELECT value FROM memories WHERE key=? AND collection_name='other'",
                    (key,),
                ).fetchone()
                require(row == (value,), "lost write")
                expected[key] = value
        return times, expected

    start = initial = peaks = None
    env = {"HOME": str(root)}
    if refine:
        env["LEVARA_PERSONAL_REFINE"] = refine
    with process(args, root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with (
            personal(state, project=str(project)) as sock,
            closing(sqlite3.connect(dbfile, uri=True, timeout=30)) as db,
        ):
            uid, info = next(iter(listing(state).items()))
            pids = dict(worker=info["pid"], model=model.pid, registry=registry.pid)
            phases = {}
            for col, items in records.items():
                start_phase()
                for key, value in items.items():
                    save(col, key, value)
                phases[col] = finish_phase()
                require(
                    all(k + " " + v in model.full for k, v in items.items()),
                    "incomplete seed",
                )
            seed = sum(map(len, records.values()))
            require(len(model.calls) == seed, "repeated seed")
            reads, queue, ranks = [], [], {}
            start_phase()
            with ThreadPoolExecutor(4) as pool:
                tasks = [pool.submit(writer, i) for i in range(4)]
                for n, (col, label, q, acceptable) in enumerate(queries):
                    sleep(max(0, start + n - perf_counter()))
                    begin = perf_counter()
                    hits = call(sock, "recall_memory", collection=col, query=q)[
                        "results"
                    ]
                    reads.append(1000 * (perf_counter() - begin))
                    require(
                        len(model.query_ms) == n + 1 and q in model.full,
                        "missing live inference",
                    )
                    require(
                        hits
                        and all(records[col].get(h["key"]) == h["value"] for h in hits),
                        "stale hit",
                    )
                    ranks[label] = next(
                        (i for i, h in enumerate(hits, 1) if h["key"] in acceptable), 0
                    )
                    queue.append(counts())
                    sample()
                streams = [t.result() for t in tasks]
            load = finish_phase()
            writes = [t for stream, _ in streams for t in stream]
            records["other"] = {k: v for _, items in streams for k, v in items.items()}
            require(
                db.execute("PRAGMA integrity_check").fetchall() == [("ok",)],
                "integrity",
            )
            inventory = {}
            for col, items in records.items():
                inventory[col] = {
                    mid: (k, v)
                    for mid, k, v in db.execute(
                        "SELECT id,key,value FROM memories WHERE collection_name=? AND owner_id=''",
                        (col,),
                    )
                }
                require(
                    dict(inventory[col].values()) == items
                    and len(inventory[col]) == len(items),
                    "SQL inventory",
                )
            calls = len(model.calls)
            require(
                sum(model.batches) == calls - len(queries) > seed,
                "missing document inference",
            )
        for col, expected in inventory.items():
            verify_log(
                storage / "personal/collections" / ("_memories_" + col),
                col,
                expected,
                [],
                model.full,
                True,
                True,
            )
        exact = 0
        with personal(state, id=uid) as sock:
            for col, label, q, acceptable in queries:
                vec = model.full[q]
                docs = inventory[col]
                top = sorted(
                    docs,
                    key=lambda mid: math.sumprod(vec, model.full[" ".join(docs[mid])]),
                    reverse=True,
                )[:5]
                hits = api(
                    sock, "search", dict(collection="_memories_" + col, vector=vec, k=5)
                )["results"]
                exact += len(set(top) & {h["id"] for h in hits})
        require(len(model.calls) == calls, "unexpected inference on reopen")
        quality = {}
        for name in ("memory", "docs"):
            indexes = [i for i, row in enumerate(queries) if row[0] == name]
            quality[name] = dict(
                semantic.metrics([ranks[queries[i][1]] for i in indexes]),
                read=latency([reads[i] for i in indexes]),
            )
        result = dict(
            index=phases,
            load=load,
            quality=quality,
            read=latency(reads),
            write=latency([t for t, _ in writes]),
            scheduled=latency([t for _, t in writes]),
            writes=len(writes),
            peak_queue=max(queue),
            documents=calls - seed - len(queries),
            verified_ids=sum(map(len, inventory.values())),
            exact_hits=exact,
            exact_total=len(queries) * 5,
            requests=[
                [label, round(t, 3), round(p, 3), ranks[label]]
                for (_, label, _, _), t, p in zip(
                    queries, reads, model.query_ms, strict=True
                )
            ],
        )
        if refine:
            # One reader, one full authorized page per question. Negative means bypass.
            lines = (root / "log").read_text().splitlines()
            matches = [
                int(line.split("=")[-1])
                for line in lines
                if line.startswith("personal_refine matches=")
            ]
            require(len(matches) == len(queries), "missing refinement trace")
            require(min(matches) == -1 and max(matches) > 0, "inactive gate")
            result["lexical_matches"] = matches
            if refine == "hybrid-trace":
                require("personal_hybrid error" not in lines, "hybrid SQL failure")
                trace = [
                    [int(field.split("=")[1]) for field in line.split()[1:]]
                    for line in lines
                    if line.startswith("personal_hybrid ")
                ]
                require(len(trace) == len(queries), "missing hybrid trace")
                require(any(n for n, _ in trace), "no independent candidates")
                for (n, mask), m in zip(trace, matches, strict=True):
                    require(0 <= n <= 10 and 0 <= mask < 32, "invalid union")
                    require(mask.bit_count() <= n and (m >= 0 or n == 0), "bad gate")
                result["hybrid_trace"] = trace
        return result


if __name__ == "__main__":
    binary, weights, work, source = map(Path.resolve, map(Path, sys.argv[1:5]))
    refine = {"e5-refine": "trace", "e5-hybrid": "hybrid-trace"}.get(sys.argv[5], "")
    mode = "e5" if refine else sys.argv[5]
    expected = {"gemma": semantic.SHA, "e5": E5_SHA}[mode]
    require(sha(weights) == expected, "unexpected GGUF")
    corpus = json.loads(source.read_bytes())
    with (
        tempfile.TemporaryDirectory(dir=work) as tmp,
        semantic.encoder(Path(tmp), weights, mode) as model,
    ):
        data = measure(Path(tmp), binary, model, corpus, refine)
    data.update(
        model=model.name,
        weights=expected,
        binary=sha(binary),
        corpus=sha(source),
        stand=sha(Path(__file__)),
        manifest=corpus["manifest"],
    )
    print(json.dumps(data))
