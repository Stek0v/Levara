"""Cold Personal MCP lab. Run seed once in an empty private workdir, then compare in ABBA order."""

import argparse
from contextlib import closing
import json
from pathlib import Path
import sqlite3
import time

from project_idle import usage
from project_personal_bm25 import distractors, observe, pending, recall, seed_dense
from project_personal_corpus import E5_SHA, tokens
from project_personal_integrity import listing, personal, process, require, wait_for
from project_personal_lazy import latency
from project_personal_ram import loaded
from project_personal_real import sha
import project_personal_semantic as semantic
from retrieval_quality import ROOT, supports


def corpus(model):
    source = json.loads(
        (ROOT / "benchmark/retrieval_quality_holdout_cases.json").read_bytes()
    )
    docs, questions = {}, []
    for i, path in enumerate(source["documents"]):
        words = (ROOT / path).read_text().split()
        start = 0
        while start < len(words):
            key = f"d{i:02}-{start}"
            end = min(len(words), start + 170)
            while (
                tokens(model.port_full, f"passage: {key} " + " ".join(words[start:end]))
                > 500
            ):
                end -= 10
                require(end > start, "word exceeds token budget")
            docs[key] = " ".join(words[start:end])
            if end == len(words):
                break
            start += max(1, (end - start) * 7 // 10)
    for case in source["cases"]:
        keys = [
            k
            for k, v in docs.items()
            if k.startswith("d%02d-" % case["doc"]) and supports(v, case["answer_all"])
        ]
        if keys:
            questions.append(["docs", case["id"], case["query"], keys])
        else:
            require(
                not supports(
                    (ROOT / source["documents"][case["doc"]]).read_text(),
                    case["answer_all"],
                ),
                "split lost answer",
            )
    require(len(questions) == 57, "changed holdout")
    return docs, questions


def seed(root, args, env, model, state, dbfile):
    project = root / "project"
    project.mkdir(mode=0o700)
    docs, questions = corpus(model)
    items = [(k, v, "memory", "fact") for k, v in docs.items()]
    items.extend(distractors(10000 - len(items), False))
    rows = [
        (f"cold-{i}", k, v, "docs", room, hall)
        for i, (k, v, room, hall) in enumerate(items)
    ]
    with process(args, root, env):
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, project=str(project)) as sock:
            seed_dense(sock, model, "docs", rows)
            last_write = time.perf_counter()
        close_ms = (time.perf_counter() - last_write) * 1000
    with closing(sqlite3.connect(dbfile.as_uri() + "?mode=rw", uri=True)) as db, db:
        db.executemany(
            """INSERT INTO memories(id,key,value,collection_name,room,hall,
            type,owner_id,created_at,updated_at)
            VALUES(?,?,?,?,?,?,'fact','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
            rows,
        )
    (root / "fixture.json").write_text(
        json.dumps([dict(docs=dict((k, v) for k, v, *_ in items)), questions])
    )
    return close_ms


def trial(root, args, env, model, state, dbfile):
    records, questions = json.loads((root / "fixture.json").read_bytes())
    semantic.QUESTIONS = {q[2] for q in questions}
    model.query_ms, model.batches = [], []
    log = root / "log"
    offset = log.stat().st_size
    result = {}
    model_start = usage(model.pid)["cpu_s"]
    start = time.perf_counter()
    with process(args, root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        ready = time.perf_counter()
        (uid,) = listing(state)
        attach = time.perf_counter()
        with personal(state, id=uid) as sock:
            opened = time.perf_counter()
            first, rank, keys = recall(sock, questions[0], records, "all")
            answered = time.perf_counter()
            model_cpu = usage(model.pid)["cpu_s"] - model_start
            pid = listing(state)[uid]["pid"]
            pids = dict(worker=pid, registry=registry.pid, model=model.pid)
            require(
                len(model.query_ms) == 1 and loaded(pid),
                "probe did not open HNSW via E5",
            )
            result.update(
                registry_ms=(ready - start) * 1000,
                attach_ms=(opened - attach) * 1000,
                first_ms=first,
                total_ms=(answered - start) * 1000,
                startup_cpu_s=usage(pid)["cpu_s"] + usage(registry.pid)["cpu_s"],
                startup_model_cpu_s=model_cpu,
                first_e5_ms=model.query_ms[0],
                first_worker_mib=usage(pid)["rss"] / 2**20,
            )
            ranks, times = [rank], []
            with observe(pids, result):
                for row in questions[1:]:
                    ms, r, _ = recall(sock, row, records, "all")
                    times.append(ms)
                    ranks.append(r)
            result.update(quality=semantic.metrics(ranks), warm=latency(times))
            wait_for(lambda: not loaded(pid))
            wait_for(lambda: b"personal_bm25 evicted" in log.read_bytes()[offset:])
            require(not loaded(pid), "collection still loaded")
            result["idle_worker_mib"] = usage(pid)["rss"] / 2**20
            idle = result["reopen"] = {}
            n = len(model.query_ms)
            offset_reopen = log.stat().st_size
            with observe(pids, idle):
                ms, _, again = recall(sock, questions[0], records, "all")
            require(
                keys == again and len(model.query_ms) == n + 1 and loaded(pid),
                "idle mismatch",
            )
            require(
                b"personal_bm25 opened" in log.read_bytes()[offset_reopen:],
                "BM25 not reopened",
            )
            idle["ms"] = ms
            idle["e5_ms"] = model.query_ms[-1]
            require(
                not model.batches
                and b"personal_hybrid error" not in log.read_bytes()[offset:],
                "unexpected background inference or hybrid fallback",
            )
            with closing(sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)) as db:
                require(
                    not pending(db)
                    and db.execute("SELECT COUNT(*) FROM memories").fetchone()[0]
                    == 10000,
                    "fixture changed",
                )
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("work", type=Path)
    parser.add_argument("weights", type=Path)
    parser.add_argument("binaries", type=Path, nargs="+")
    parser.add_argument(
        "--fresh", action="store_true", help="Seed a separate new project per trial"
    )
    opts = parser.parse_args()
    root = opts.work.resolve()
    env = {
        "HOME": str(root),
        "LEVARA_PERSONAL_REFINE": "adaptive",
        "LEVARA_PERSONAL_INDEX_DUTY": "50",
    }
    require(sha(opts.weights) == E5_SHA, "unexpected E5")
    with semantic.encoder(root, opts.weights.resolve(), "e5") as model:
        base = root
        for i, binary in enumerate(opts.binaries):
            root = base / str(i) if opts.fresh else base
            if opts.fresh:
                root.mkdir(mode=0o700)
            state = root / "state"
            dbfile = root / "project/.levara/data/levara.db"
            env["HOME"] = str(root)
            args = [
                binary.resolve(),
                "personal",
                "serve",
                "-state",
                state,
                "-project-idle-timeout=4s",
                "-embed-model",
                model.name,
                "-embed-endpoint",
                f"http://127.0.0.1:{model.server_port}/v1/embeddings",
            ]
            close_ms = (
                seed(root, args, env, model, state, dbfile) if opts.fresh else None
            )
            folder = dbfile.parent / "personal/collections/_memories_docs"
            graph = folder / "hnsw.snapshot"
            before = graph.stat() if graph.exists() else None
            with closing(sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)) as db:
                built = db.execute(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name LIKE 'personal_bm25_%')"
                ).fetchone()[0]
            data = trial(root, args, env, model, state, dbfile)
            data.update(
                prebuilt_bm25=bool(built),
                seed_close_ms=close_ms,
                snapshot_bytes=before.st_size if before else 0,
                same_snapshot=bool(
                    before and graph.exists() and before.st_ino == graph.stat().st_ino
                ),
                binary=sha(binary),
                fixture=sha(root / "fixture.json"),
                stand=sha(Path(__file__)),
            )
            print(json.dumps(data), flush=True)
