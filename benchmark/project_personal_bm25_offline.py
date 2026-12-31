"""Model-free companion to project_personal_bm25. Never open a live project."""

import argparse
from contextlib import closing
import json
from pathlib import Path
import sqlite3
import tempfile
from time import perf_counter
from types import SimpleNamespace

from project_personal_bm25 import (
    distractors,
    latency,
    listing,
    observe,
    paired,
    personal,
    process,
    recall,
    require,
    save,
    semantic,
    sha,
    wait_for,
)


def run(root, opts, data):
    project, state = root / "project", root / "state"
    project.mkdir()
    dbfile = project / ".levara/data/levara.db"
    args = [opts.binary, "personal", "serve", "-state", state]
    env = {"HOME": str(root), "LEVARA_PERSONAL_REFINE": "incremental"}
    records = data["records"]
    subset = [row for col in records for row in [q for q in data["questions"] if q[0] == col][:12]]
    result = {}
    with process(args, root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, project=str(project)):
            uid = next(iter(listing(state)))
        require(dbfile.is_file(), "missing database")
        with closing(sqlite3.connect(dbfile)) as db, db:
            for col, items in records.items():
                rows = [(k, v, "memory", "fact") for k, v in items.items()]
                rows.extend(distractors(opts.size - len(rows), False))
                db.executemany(
                    """INSERT INTO memories(id,key,value,collection_name,room,hall,
                       type,owner_id,created_at,updated_at)
                       VALUES(?,?,?,?,?,?,'fact','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
                    ((f"{col}-{i}", k, v, col, r, h) for i, (k, v, r, h) in enumerate(rows)),
                )
                items.update((k, v) for k, v, *_ in rows)
                require(len(items) == opts.size, "invalid collection size")
        with personal(state, id=uid, kill=True) as sock:
            pids = dict(worker=listing(state)[uid]["pid"], registry=registry.pid)
            result["full"] = {}
            with observe(pids, result["full"]):
                hits = [recall(sock, q, records, "all") for q in data["questions"]]
                result["full"].update(
                    quality=semantic.metrics([h[1] for h in hits]),
                    read=latency([h[0] for h in hits]),
                    first_open_ms={
                        col: round(
                            hits[next(i for i, q in enumerate(data["questions"]) if q[0] == col)][0], 3
                        )
                        for col in records
                    },
                )
            with observe(pids, result):
                result["filters"] = paired(sock, records, subset, SimpleNamespace(query_ms=[]))
            for word in ("oldneedle", "newneedle"):
                save(sock, "memory", "probe", word)
                records["memory"]["probe"] = word
                row = ("memory", "", "lookup " + word, ["probe"])
                require(recall(sock, row, records, "both")[1] == 1, "indexed write")
        start = perf_counter()
        with personal(state, id=uid) as sock:
            require(recall(sock, row, records, "both")[1] == 1, "lost write on crash")
            result["crash_reopen_ms"] = round((perf_counter() - start) * 1000, 3)
            stale = ("memory", "", "lookup oldneedle", ["probe"])
            require(recall(sock, stale, records, "both")[1] == 0, "stale after crash")
        log = (root / "log").read_bytes()
        require(log.count(b"personal_bm25 opened") >= 3 and b"personal_hybrid error" not in log, "fallback")
        with closing(sqlite3.connect(dbfile)) as db:
            require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "integrity")
    result.update(
        stand=sha(Path(__file__)),
        rows_per_collection=opts.size,
        binary=sha(opts.binary),
        corpus=sha(opts.corpus),
    )
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("binary", "work", "corpus"):
        parser.add_argument(arg, type=lambda s: Path(s).resolve())
    parser.add_argument("--size", type=int, default=10000)
    opts = parser.parse_args()
    with tempfile.TemporaryDirectory(dir=opts.work) as tmp:
        print(json.dumps(run(Path(tmp), opts, json.loads(opts.corpus.read_bytes()))))
