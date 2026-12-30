"""Rank a wider pool of physical dialogue records before packing the reader context.

python -m benchmark.public_wide_pool --baseline RUN --report CAPTURE --fixture FIXTURE --output ranked.json
"""
import argparse
from collections import defaultdict
from contextlib import closing
import json
from pathlib import Path
import re
import sqlite3

from .memory_retrieval_public import digest_file
from .public_reader import fingerprint

DEPTH = 40
STOP = set("""a an the of for to in on at i my me did does do is are was were have has had
and or what which who how when where why with from that it s""".split())


def ranked_scope(db, collection, questions):
    """Only the selected conversation's public text enters this ephemeral search index."""
    rows = db.execute("SELECT id,value FROM corpus WHERE collection=? ORDER BY key", (collection,)).fetchall()
    ids = [r[0] for r in rows]
    scoped = set(ids)
    result = []
    with closing(sqlite3.connect(":memory:")) as index:
        index.execute("CREATE VIRTUAL TABLE docs USING fts5(body, tokenize='porter unicode61')")
        index.executemany("INSERT INTO docs(rowid,body) VALUES (?,?)", ((i, v) for i, (_, v) in enumerate(rows, 1)))
        for dataset, qid, question, captured in questions:
            if len(captured) != len(set(captured)) or not scoped.issuperset(captured):
                raise ValueError(f"captured records out of scope or duplicated for {qid}")
            terms = sorted(set(re.findall(r"[^\W_]+", question.casefold())) - STOP)
            expr = " OR ".join(f'"{token}"' for token in terms)
            ranked = index.execute("SELECT rowid FROM docs WHERE docs MATCH ? ORDER BY rank,rowid LIMIT ?",
                                   (expr, DEPTH)).fetchall() if expr else []
            result.append({"dataset": dataset, "qid": qid, "sql_ids": captured,
                           "fts_ids": [ids[n - 1] for (n,) in ranked]})
    return result


def run(baseline, report, fixture, output):
    path = (fixture / "fixture.sqlite3").resolve(strict=True)
    cases = json.loads((baseline / "cases.json").read_bytes())
    manifest = json.loads((baseline / "manifest.json").read_bytes())
    fixture_sha = digest_file(path)
    capture_sha = digest_file(report)
    capture = json.loads(report.read_bytes())
    if (fingerprint(cases) != manifest["cases_sha256"] or manifest["questions"] != len(cases)
            or capture_sha != manifest["capture_sha256"] or fixture_sha != capture["fixture"]["fixture_sha256"]):
        raise ValueError("frozen cohort, capture or fixture checksum mismatch")
    raw = {(r["dataset"], r["qid"]): r for r in capture["rows"]}
    keys = [(c["dataset"], c["qid"]) for c in cases]
    if len(raw) != len(capture["rows"]) or len(set(keys)) != len(cases):
        raise ValueError("duplicate question identity")
    by_scope = defaultdict(list)
    pool = {}
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        for key, case in zip(keys, cases, strict=True):
            match = db.execute("SELECT collection,question FROM questions WHERE dataset=? AND qid=?", key).fetchone()
            if not match or match[1] != case["question"]:
                raise ValueError(f"question/scope drift for {key}")
            row = raw[key]
            ids = row["raw_result_ids"]
            if row["error"] is not None or ids[:5] != case["retrieved_ids"]:
                raise ValueError(f"captured top five differs from reader control for {key}")
            by_scope[match[0]].append((*key, match[1], ids))
        for scope, queries in by_scope.items():
            for row in ranked_scope(db, scope, queries):
                pool[row["dataset"], row["qid"]] = row
    payload = dict(cases_sha256=manifest["cases_sha256"], capture_sha256=capture_sha, fixture_sha256=fixture_sha,
                   ranker_sha256=digest_file(Path(__file__)), sqlite=sqlite3.sqlite_version,
                   sql_max_depth=20, fts_max_depth=DEPTH, rows=[pool[k] for k in keys])
    output.parent.mkdir(parents=True, exist_ok=True)
    with output.open("x") as f:
        json.dump(payload, f, indent=2)
        f.write("\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("baseline", "report", "fixture", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()
    run(args.baseline, args.report, args.fixture, args.output)
