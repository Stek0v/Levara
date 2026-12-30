"""Personal retrieval lab. Private corpus and local E5 GGUF, disposable project.

The default uses 16 key/value splits of each E5 passage. --dense uses distinct passages.
Only the original 96 labelled queries count toward main Recall@5.
"""

import argparse
from array import array
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
import json
from pathlib import Path
import random
import re
import sqlite3
import sys
import tempfile
from threading import Event, Thread
from time import perf_counter, sleep

from project_idle import usage
from project_personal_corpus import E5_SHA
from project_personal_integrity import api, call, listing, personal, process, require, wait_for
from project_personal_lazy import latency
from project_personal_mixed import verify_log
from project_personal_ram import loaded
from project_personal_real import sha
import project_personal_semantic as semantic

IDLE = 12
SCOPES = {
    "all": {},
    "room": {"room": "memory"},
    "hall": {"hall": "fact"},
    "both": {"room": "memory", "hall": "fact"},
}


@contextmanager
def observe(pids, result):
    initial = {name: usage(pid) for name, pid in pids.items()}
    peaks = {name: u["rss"] for name, u in initial.items()}
    stop = Event()

    def sample():
        while not stop.wait(0.05):
            for name, pid in pids.items():
                peaks[name] = max(peaks[name], usage(pid)["rss"])

    thread = Thread(target=sample)
    thread.start()
    start = perf_counter()
    try:
        yield start
    finally:
        elapsed = perf_counter() - start
        stop.set()
        thread.join()
    end = {name: usage(pid) for name, pid in pids.items()}
    cpu = {k: round(u["cpu_s"] - initial[k]["cpu_s"], 3) for k, u in end.items()}
    result.update(
        elapsed_s=round(elapsed, 3),
        cpu_s=cpu,
        cpu_pct=round(100 * sum(cpu.values()) / elapsed, 2),
        rss_mib={k: round(max(v, end[k]["rss"]) / 2**20, 2) for k, v in peaks.items()},
    )


def distractors(n, dense):
    # All rows need real vectors: lazy recovery re-queues every missing ID.
    # Rotate split positions without changing the exact E5 input "key value".
    # One shared bank for both collections, independent of questions/labels.
    rng = random.Random(42)
    topics = (
        "память",
        "индекс",
        "очередь",
        "модель",
        "файл",
        "журнал",
        "memory",
        "index",
        "queue",
        "model",
        "file",
        "snapshot",
        "project",
        "cache",
    )
    splits = 1 if dense else 16
    for i in range(n):
        pos = i % splits
        if not pos:
            words = [f"background{i:05}"] + rng.choices(topics, k=max(6, splits))
        key, value = " ".join(words[: pos + 1]), " ".join(words[pos + 1 :])
        room = ("memory", "deploy", "observability", "task-runtime")[i % 4]
        hall = ("fact", "discovery", "advice", "event")[(i // 4) % 4]
        yield (key, value, room, hall)


def seed_dense(sock, model, col, rows):
    texts = list(dict.fromkeys(k + " " + v for _, k, v, *_ in rows))
    missing = [text for text in texts if text not in model.full]
    for pos in range(0, len(missing), 12):
        batch = missing[pos : pos + 12]
        vectors = semantic.post(model.port_full, ["passage: " + t for t in batch], model.name)
        for text, vec in zip(batch, vectors, strict=True):
            model.full[text] = array("f", vec)
    for pos in range(0, len(rows), 128):
        records = []
        for mid, key, value, _, room, hall in rows[pos : pos + 128]:
            records.append(
                dict(
                    id=mid,
                    vector=list(model.full[key + " " + value]),
                    metadata=dict(
                        memory_id=mid,
                        collection=col,
                        owner_id="",
                        key=key,
                        value=value,
                        type="fact",
                        room=room,
                        hall=hall,
                    ),
                )
            )
        result = api(sock, "batch_insert", dict(collection="_memories_" + col, records=records))
        require(result["inserted"] == len(records), "partial vector batch")
    return len(texts)


def recall(sock, row, records, scope):
    col, _, query, targets = row
    filters = SCOPES[scope]
    start = perf_counter()
    hits = call(sock, "recall_memory", collection=col, query=query, **filters)["results"]
    elapsed = (perf_counter() - start) * 1000
    keys = [hit["key"] for hit in hits]
    require(len(keys) == len(set(keys)), "duplicate hit")
    for hit in hits:
        require(
            records[col].get(hit["key"]) == hit["value"]
            and hit["owner_id"] == ""
            and hit["supersession_state"] == "active"
            and all(hit[k] == v for k, v in filters.items()),
            "stale or out-of-scope hit",
        )
    rank = next((i for i, key in enumerate(keys, 1) if key in targets), 0)
    return elapsed, rank, keys


def paired(sock, records, subset, model):
    # Rotate first position so a repeated question does not favour one filter.
    times = {k: [] for k in SCOPES}
    ranks = {k: [] for k in SCOPES}
    calls = {k: 0 for k in SCOPES}
    for i, row in enumerate(subset):
        names = list(SCOPES)
        shift = i % len(names)
        for scope in names[shift:] + names[:shift]:
            before = len(model.query_ms)
            elapsed, rank, _ = recall(sock, row, records, scope)
            calls[scope] += len(model.query_ms) - before
            times[scope].append(elapsed)
            ranks[scope].append(rank)
    return {
        k: dict(read=latency(times[k]), quality=semantic.metrics(ranks[k]), inference=calls[k])
        for k in SCOPES
    }


def pending(db):
    statuses = dict(db.execute("SELECT status,count(*) FROM memory_index_jobs GROUP BY status"))
    require(set(statuses) <= {"completed", "pending", "running"}, statuses)
    return statuses.get("pending", 0) + statuses.get("running", 0)


def drain(db):
    start = perf_counter()
    while pending(db):
        require(perf_counter() - start < 2400, "stalled index")
        sleep(0.2)
    return round(perf_counter() - start, 3)


def save(sock, col, key, value):
    call(sock, "save_memory", collection=col, key=key, value=value, **SCOPES["both"])


def routing_cases(records, questions):
    # Derive probes before adding distractors. Require all three adjacent terms
    # to identify one source even when their order is ignored. No ranks used.
    probes = []
    for col, items in records.items():
        words = {k: re.findall(r"[^_\W]+", v.lower()) for k, v in items.items()}
        postings = defaultdict(set)
        for key, tokens in words.items():
            for word in tokens:
                postings[word].add(key)
        count = 0
        for key, tokens in words.items():
            for a, b, c in zip(tokens, tokens[1:], tokens[2:]):
                if min(map(len, (a, b, c))) < 5 or len({a, b, c}) != 3 or not (a + b + c).isalpha():
                    continue
                if len(postings[a] & postings[b] & postings[c]) != 1:
                    continue
                scope = list(SCOPES)[count % len(SCOPES)]
                probes.append(((col, key, key, [key]), "exact", scope))
                probes.append(((col, key, f"{a} {b} {c}", [key]), "lexical", scope))
                count += 1
                break
            if count == 12:
                break
        require(count == 12, "not enough lexical probes")
    random.Random(42).shuffle(probes)
    cases = []
    for i, row in enumerate(questions):
        cases.append((row, "semantic", "all"))
        if i % 2:
            cases.append(probes[i // 2])
    require(len({row[2] for row, _, _ in cases}) == len(cases) == 144, "duplicate routing queries")
    return cases


def mixed(sock, db, uri, pids, model, records, cases, trace, mode):
    def writer(lane):
        times = []
        expected = {}
        with closing(sqlite3.connect(uri, uri=True, timeout=30)) as check:
            for n in range(8 * len(cases)):
                i = lane * 8 + n % 8
                key = f"w{i:02}"
                value = records["memory"][f"m{i + 32 * (n // 8 % 2):02}"]
                due = start + n / 8
                sleep(max(0, due - perf_counter()))
                begin = perf_counter()
                save(sock, "other", key, value)
                end = perf_counter()
                times.append(((end - begin) * 1000, (end - due) * 1000))
                row = check.execute(
                    "SELECT value FROM memories WHERE key=? AND collection_name='other'", (key,)
                ).fetchone()
                require(row == (value,), "lost write")
                expected[key] = value
        return times, expected

    reads, delays, queue, ranks, load = [], [], [], [], {}
    routes = []
    probe = None
    opened = trace()[0]
    docs = sum(model.batches)
    with observe(pids, load) as start, ThreadPoolExecutor(4) as pool:
        tasks = [pool.submit(writer, i) for i in range(4)]
        for n, (row, kind, scope) in enumerate(cases):
            due = start + n
            sleep(max(0, due - perf_counter()))
            before = len(model.query_ms)
            elapsed, rank, keys = recall(sock, row, records, scope)
            delays.append((perf_counter() - due) * 1000)
            calls = len(model.query_ms) - before
            require(keys and calls in (0, 1) and (row[2] in model.full) == bool(calls), "invalid inference")
            if mode != "adaptive":
                require(calls == 1, "missing baseline inference")
            elif kind == "exact":
                require(calls == 0 and rank == 1, "exact lookup missed SQL")
            routes.append("e5" if calls else "sql" if kind == "exact" else "bm25")
            reads.append(elapsed)
            ranks.append(rank)
            queue.append(pending(db))
            if probe is None and kind == "semantic" and trace()[0] > opened:
                probe = row
        streams = [t.result() for t in tasks]
        load["busy_s"] = round(perf_counter() - start, 3)
        load["drain_s"] = drain(db)
    load["documents"] = sum(model.batches) - docs
    require(load["documents"] > 0, "missing writer inference")
    writes = [t for stream, _ in streams for t in stream]
    records["other"] = {k: v for _, items in streams for k, v in items.items()}

    def summary(idx):
        return dict(
            **semantic.metrics([ranks[i] for i in idx]),
            read=latency([reads[i] for i in idx]),
            routes=dict(Counter(routes[i] for i in idx)),
        )

    main = [i for i, (_, kind, _) in enumerate(cases) if kind == "semantic"]
    quality = {"all": semantic.metrics([ranks[i] for i in main])}
    if len(cases) > len(main):
        load["routing"] = dict(
            overall=summary(range(len(cases))),
            by_kind={
                k: summary([i for i, (_, kind, _) in enumerate(cases) if kind == k])
                for k in ("semantic", "exact", "lexical")
            },
            by_scope={
                k: summary(
                    [i for i, (_, kind, scope) in enumerate(cases) if scope == k and kind != "semantic"]
                )
                for k in SCOPES
            },
            by_route={
                k: summary([i for i, route in enumerate(routes) if route == k]) for k in sorted(set(routes))
            },
        )
        if mode == "adaptive":
            for route in ("sql", "bm25", "e5"):
                require(
                    any(r == route and 0 < rank <= 5 for r, rank in zip(routes, ranks)), "missing route hit"
                )
    for name in ("memory", "docs"):
        idx = [i for i in main if cases[i][0][0] == name]
        quality[name] = dict(semantic.metrics([ranks[i] for i in idx]), read=latency([reads[i] for i in idx]))
    load.update(
        quality=quality,
        read=latency(reads),
        scheduled_read=latency(delays),
        inference=latency(model.query_ms),
        write=latency([t for t, _ in writes]),
        scheduled_write=latency([t for _, t in writes]),
        writes=len(writes),
        peak_queue=max(queue),
        first_open_ms={
            col: round(reads[next(i for i, q in enumerate(cases) if q[0][0] == col)], 3)
            for col in ("memory", "docs")
        },
    )
    return load, probe or cases[0][0]


def run(root, opts, model, corpus):
    project, state = root / "project", root / "state"
    project.mkdir()
    storage = project / ".levara/data"
    dbfile = (storage / "levara.db").as_uri()
    uri = dbfile + "?mode=ro"
    args = [opts.binary, "personal", "serve", "-state", state, f"-project-idle-timeout={IDLE}s"]
    embed = [
        "-embed-model",
        model.name,
        "-embed-endpoint",
        f"http://127.0.0.1:{model.server_port}/v1/embeddings",
    ]
    env = {"HOME": str(root), "LEVARA_PERSONAL_REFINE": opts.mode}
    records, queries = corpus["records"], corpus["questions"]
    semantic.QUESTIONS = {q for _, _, q, _ in queries}
    require(len(semantic.QUESTIONS) == len(queries) == 96, "duplicate or missing question")
    cases = routing_cases(records, queries) if opts.routing else [(q, "semantic", "all") for q in queries]
    semantic.QUESTIONS = {row[2] for row, _, _ in cases}
    model.query_ms, model.batches = [], []
    subset = [row for col in records for row in [q for q in queries if q[0] == col][:12]]
    extra = {
        col: [
            (f"{col}-bg-{i}", k, v, col, room, hall)
            for i, (k, v, room, hall) in enumerate(distractors(opts.size - len(items), opts.dense))
        ]
        for col, items in records.items()
    }
    result = dict(
        mode=opts.mode,
        rows_per_collection=opts.size,
        vectors={col: opts.size for col in records},
        distinct_distractor_passages={},
        scope_labels=[q[1] for q in subset],
        seed={},
        idle={},
        scoped={},
        lexical={},
    )

    def trace():
        log = (root / "log").read_bytes()
        require(b"personal_hybrid error" not in log, "incremental fallback")
        return log.count(b"personal_bm25 opened"), log.count(b"personal_bm25 evicted")

    with process(args + embed, root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with (
            personal(state, project=str(project)) as sock,
            closing(sqlite3.connect(uri, uri=True, timeout=30)) as db,
        ):
            uid, info = next(iter(listing(state).items()))
            pids = dict(worker=info["pid"], model=model.pid, registry=registry.pid)
            with observe(pids, result["seed"]):
                for col, items in records.items():
                    for key, value in items.items():
                        save(sock, col, key, value)
                    drain(db)
                    require(all(k + " " + v in model.full for k, v in items.items()), "incomplete seed")
                    result["distinct_distractor_passages"][col] = seed_dense(sock, model, col, extra[col])
                    print("seeded", col, file=sys.stderr, flush=True)
    if opts.index_duty:
        env["LEVARA_PERSONAL_INDEX_DUTY"] = str(opts.index_duty)
        result["index_duty"] = opts.index_duty
    with process(args + embed, root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        pids["registry"] = registry.pid
        # SQL bulk fixture is inserted only with a fully detached worker.
        with closing(sqlite3.connect(dbfile + "?mode=rw", uri=True)) as db, db:
            for col, rows in extra.items():
                db.executemany(
                    """INSERT INTO memories(id,key,value,collection_name,room,hall,
                    type,owner_id,created_at,updated_at)
                    VALUES(?,?,?,?,?,?,'fact','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
                    rows,
                )
                records[col].update({k: v for _, k, v, *_ in rows})
                require(len(records[col]) == opts.size, "seed count")
        reopen = perf_counter()
        with personal(state, id=uid) as sock, closing(sqlite3.connect(uri, uri=True, timeout=30)) as db:
            result["attach_ms"] = round((perf_counter() - reopen) * 1000, 3)
            pid = pids["worker"] = listing(state)[uid]["pid"]
            require(not loaded(pid), "eager vector load")
            initial = trace()
            result["load"], probe = mixed(sock, db, uri, pids, model, records, cases, trace, opts.mode)
            print("mixed complete", file=sys.stderr, flush=True)
            with observe(pids, result["scoped"]):
                result["scoped"]["filters"] = paired(sock, records, subset, model)
            _, _, keys = recall(sock, probe, records, "all")
            before = trace()
            if opts.mode in ("incremental", "adaptive"):
                require(before[0] > initial[0], "no incremental index opening")
            idle = result["idle"]
            idle["before_mib"] = round(usage(pid)["rss"] / 2**20, 2)
            with observe(pids, idle):
                sleep(IDLE)
                wait_for(lambda: not loaded(pid))
                if opts.mode in ("incremental", "adaptive"):
                    wait_for(lambda: trace()[1] > before[1])
            idle["after_mib"] = round(usage(pid)["rss"] / 2**20, 2)
            ms, _, after = recall(sock, probe, records, "all")
            require(after == keys, "changed after idle")
            idle["reopen_ms"] = round(ms, 3)
            if opts.mode in ("incremental", "adaptive"):
                require(trace()[0] > before[0], "no incremental idle reload")
            require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "integrity")
            inventory = {}
            for col, items in records.items():
                rows = {
                    mid: (k, v)
                    for mid, k, v in db.execute(
                        "SELECT id,key,value FROM memories WHERE collection_name=? AND owner_id=''", (col,)
                    )
                }
                require(dict(rows.values()) == items and len(rows) == len(items), "SQL inventory")
                inventory[col] = rows
        for col, rows in inventory.items():
            verify_log(
                storage / "personal/collections" / ("_memories_" + col), col, rows, [], model.full, True, True
            )
        result["verified_vectors"] = sum(map(len, inventory.values()))
        with personal(state, id=uid) as sock:
            ms, _, after = recall(sock, probe, records, "all")
            require(after == keys, "changed after project close")
            result["reopen_read_ms"] = round(ms, 3)
        result["opens"], result["evictions"] = trace()
    if opts.routing:
        return result
    # Separate worker with no embedding endpoint: literal + SQL lexical fallback.
    with process(args, root, {"HOME": str(root)}) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, id=uid) as sock:
            pids = dict(worker=listing(state)[uid]["pid"], registry=registry.pid)
            with observe(pids, result["lexical"]):
                result["lexical"]["filters"] = paired(sock, records, subset, model)
            require(not loaded(pids["worker"]), "unexpected lexical vector load")
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("binary", "weights", "work", "corpus"):
        parser.add_argument(arg, type=lambda s: Path(s).resolve())
    parser.add_argument("mode", choices=("hybrid", "incremental", "adaptive"))
    parser.add_argument("--size", type=int, default=10000)
    parser.add_argument("--dense", action="store_true")
    parser.add_argument("--routing", action="store_true", help="Interleave 24 exact and 24 lexical probes")
    parser.add_argument(
        "--index-duty", type=int, help="Personal background encoder budget after seed (1–100)"
    )
    options = parser.parse_args()
    if options.index_duty is not None and not 1 <= options.index_duty <= 100:
        parser.error("--index-duty must be 1–100")
    if (options.routing and options.mode == "hybrid") or (not options.routing and options.mode == "adaptive"):
        parser.error("--routing compares incremental and adaptive")
    require(sha(options.weights) == E5_SHA, "unexpected GGUF")
    data = json.loads(options.corpus.read_bytes())
    require(options.size >= max(map(len, data["records"].values())), "size below seed count")
    with (
        tempfile.TemporaryDirectory(dir=options.work) as tmp,
        semantic.encoder(Path(tmp), options.weights, "e5") as server,
    ):
        output = run(Path(tmp), options, server, data)
    output.update(
        model=server.name,
        weights=E5_SHA,
        binary=sha(options.binary),
        corpus=sha(options.corpus),
        stand=sha(Path(__file__)),
        manifest=data["manifest"],
    )
    print(json.dumps(output))
