"""Public evidence retrieval via Levara's production recall_memory MCP handler.

prepare downloads pinned source files into the cache. seed inserts corpus rows in
a disposable, initialized SQLite service with an authenticated owner. run works
with either SQL-only or already-indexed services using the same canonical row IDs.
LoCoMo uses one record per dialogue turn (including supplied image captions).
LongMemEval-S uses all speaker turns split into consecutive 4096-character
chunks per session. Dates are included. No text is truncated. Answers, image URLs,
image search prompts, summaries, evidence labels and annotation tags are excluded.
The retrieval request uses the original question verbatim. Gold-free questions
are queried and counted separately. Missing gold references are scored as misses.
LoCoMo adversarial and LongMemEval abstention questions with supplied evidence
are included for retrieval only. These metrics do not measure QA or abstention.

The primary comparison is paired, per-dataset macro evidence recall@5. MRR@5
is secondary. Compare in percentage points when baseline is zero. Keep the
question text, production defaults, fixture and method fixed across arms. No
question-specific tuning or generated retrieval prompts are part of the protocol.
The full runs are adaptations of the public datasets to persistent-record recall.
They do not reproduce the original systems' model-judged answer metrics.

Example (start the isolated service and export its authenticated LEVARA_TOKEN):
  python3 benchmark/memory_retrieval_public.py prepare --cache /tmp/public-cache --fixture /tmp/public-fixture
  python3 benchmark/memory_retrieval_public.py seed --fixture /tmp/public-fixture --url http://127.0.0.1:18131 --db /tmp/public-arm/levara.db
  python3 benchmark/memory_retrieval_public.py run --fixture /tmp/public-fixture --url http://127.0.0.1:18131 --output /tmp/base.json
  python3 benchmark/memory_retrieval_public.py compare --baseline /tmp/base.json --candidate /tmp/candidate.json
For a vector-indexed service, pre-index the same id/key/value/collection tuples
from the fixture's corpus view, using the service's configured indexer. A SQL
seed does not enqueue vector jobs.
"""
import argparse
from collections import defaultdict
from contextlib import closing
import hashlib
import json
import os
import re
import shutil
import sqlite3
import tempfile
import time
import urllib.request
import uuid
from pathlib import Path

if __package__:
    from .policy_live import origin, request
else:
    from policy_live import origin, request

LOCOMO_REV = "3eb6f2c585f5e1699204e3c3bdf7adc5c28cb376"
LONGMEM_REV = "98d7416c24c778c2fee6e6f3006e7a073259d48f"
SOURCES = {
    "locomo": (f"https://raw.githubusercontent.com/snap-research/locomo/{LOCOMO_REV}/data/locomo10.json",
               "79fa87e90f04081343b8c8debecb80a9a6842b76a7aa537dc9fdf651ea698ff4"),
    "longmemeval": (f"https://huggingface.co/datasets/xiaowu0162/longmemeval-cleaned/resolve/{LONGMEM_REV}/longmemeval_s_cleaned.json",
                    "d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442"),
}
PROTOCOL = "public-evidence-v1"
SCHEMA = """
CREATE TABLE texts(value_id INTEGER PRIMARY KEY, digest BLOB NOT NULL UNIQUE, value TEXT NOT NULL);
CREATE TABLE records(id TEXT PRIMARY KEY, collection TEXT NOT NULL, key TEXT NOT NULL,
                     value_id INTEGER NOT NULL REFERENCES texts, evidence TEXT NOT NULL, date TEXT NOT NULL);
CREATE VIEW corpus AS SELECT r.id,r.collection,r.key,r.evidence,r.date || char(10) || t.value AS value
                      FROM records r JOIN texts t USING(value_id);
CREATE INDEX record_collections ON records(collection);
CREATE TABLE questions(dataset TEXT, qid TEXT, collection TEXT, category TEXT, question TEXT,
                       gold TEXT, PRIMARY KEY(dataset,qid));
CREATE TABLE manifest(body TEXT NOT NULL);
"""


def cached_source(cache, dataset):
    url, expected = SOURCES[dataset]
    cache.mkdir(parents=True, exist_ok=True)
    path = cache / (dataset + ".json")
    if not path.exists():
        with tempfile.NamedTemporaryFile(dir=cache, delete=False) as tmp:
            try:
                with urllib.request.urlopen(url, timeout=120) as src:
                    shutil.copyfileobj(src, tmp)
                tmp.flush()
                if digest_file(Path(tmp.name)) != expected:
                    raise ValueError(f"{dataset} download hash mismatch")
                os.replace(tmp.name, path)
            finally:
                Path(tmp.name).unlink(missing_ok=True)
    if digest_file(path) != expected:
        raise ValueError(f"{dataset} cached source hash mismatch")
    return path


def digest_file(path):
    digest = hashlib.sha256()
    with path.open("rb") as src:
        for chunk in iter(lambda: src.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def json_items(path):
    """Stream one item at a time from the pinned top-level JSON array."""
    decoder = json.JSONDecoder()
    with path.open(encoding="utf-8") as src:
        buf = src.read(1024 * 1024).lstrip()
        if not buf.startswith("["):
            raise ValueError("expected an array")
        buf = buf[1:]
        while True:
            buf = buf.lstrip()
            if buf.startswith("]"):
                return
            try:
                item, end = decoder.raw_decode(buf)
            except json.JSONDecodeError:
                chunk = src.read(1024 * 1024)
                if not chunk:
                    raise
                buf += chunk
                continue
            yield item
            buf = buf[end:].lstrip()
            while not buf:
                buf = src.read(1024 * 1024).lstrip()
                if not buf:
                    raise ValueError("unterminated array")
            if buf.startswith(","):
                buf = buf[1:]
            elif not buf.startswith("]"):
                raise ValueError("expected array separator")


def collection_for(dataset, case):
    return "pubeval_" + uuid.uuid5(uuid.NAMESPACE_URL, f"{PROTOCOL}/{dataset}/{case}").hex


def add_row(db, collection, pos, evidence, date, value):
    rid = str(uuid.uuid5(uuid.NAMESPACE_URL, f"{collection}/{pos}"))
    digest = hashlib.sha256(value.encode()).digest()
    db.execute("INSERT INTO texts(digest,value) VALUES(?,?) ON CONFLICT(digest) DO NOTHING", (digest, value))
    db.execute("INSERT INTO records SELECT ?,?,?,value_id,?,? FROM texts WHERE digest=?",
               (rid, collection, f"r{pos:08}", evidence, date, digest))


def add_question(db, dataset, qid, collection, category, question, gold):
    db.execute("INSERT INTO questions VALUES(?,?,?,?,?,?)",
               (dataset, qid, collection, str(category), question, json.dumps(sorted(set(gold)))))


def locomo_gold(raw):
    # Some entries join multiple turn references with spaces/semicolons or zero-pad
    # their turn number. Preserve unparseable labels in the denominator.
    for field in raw:
        for ref in re.split(r"[;\s]+", field.strip()):
            if ref:
                match = re.fullmatch(r"D:?(\d+):(\d+)", ref)
                yield f"D{int(match[1])}:{int(match[2])}" if match else ref


def import_locomo(db, case):
    collection = collection_for("locomo", case["sample_id"])
    convo = case["conversation"]
    sessions = sorted((int(k[8:]), k) for k in convo if re.fullmatch(r"session_\d+", k))
    pos = 0
    for _, key in sessions:
        for turn in convo[key]:
            value = f"{turn['speaker']}: {turn['text']}"
            if turn.get("blip_caption"):
                value += "\n" + turn["blip_caption"]
            add_row(db, collection, pos, turn["dia_id"], convo[key + "_date_time"], value)
            pos += 1
    for i, q in enumerate(case["qa"]):
        add_question(db, "locomo", f"{case['sample_id']}/{i}", collection, q["category"],
                     q["question"], locomo_gold(q["evidence"]))


def import_longmem(db, case):
    qid = case["question_id"]
    collection = collection_for("longmemeval", qid)
    sessions, ids, dates = (case[k] for k in ("haystack_sessions", "haystack_session_ids", "haystack_dates"))
    if len(sessions) != len(ids) or len(ids) != len(dates):
        raise ValueError("unaligned haystack data")
    pos = 0
    for turns, sid, date in zip(sessions, ids, dates):
        value = "\n".join(f"{t['role']}: {t['content']}" for t in turns)
        for start in range(0, len(value), 4096):
            add_row(db, collection, pos, sid, date, value[start:start + 4096])
            pos += 1
    add_question(db, "longmemeval", qid, collection, case["question_type"],
                 case["question"], case["answer_session_ids"])


def prepare(args):
    args.fixture.mkdir(parents=True, exist_ok=True)
    dest = args.fixture / "fixture.sqlite3"
    if dest.exists():
        raise ValueError("fixture already exists")
    with tempfile.TemporaryDirectory(dir=args.fixture) as stage:
        partial = Path(stage) / "fixture.sqlite3"
        db = sqlite3.connect(partial)
        try:
            db.executescript(SCHEMA)
            for dataset, importer in (("locomo", import_locomo), ("longmemeval", import_longmem)):
                for case in json_items(cached_source(args.cache, dataset)):
                    importer(db, case)
            counts = {name: db.execute("SELECT COUNT(*) FROM " + name).fetchone()[0]
                      for name in ("records", "texts", "questions")}
            manifest = {"protocol": PROTOCOL, "sources": SOURCES, "counts": counts}
            db.execute("INSERT INTO manifest VALUES(?)", (json.dumps(manifest),))
            db.commit()
        finally:
            db.close()
        os.link(partial, dest)
    print(json.dumps(manifest))


def client(args):
    address = origin(args.url)
    headers = {"Authorization": "Bearer " + os.environ["LEVARA_TOKEN"]}
    me, _ = request(address, "GET", "/api/v1/auth/me", None, headers, time.monotonic() + 15)
    if not me.get("id") or me.get("id") == "dev-user" or me.get("is_active") is not True:
        raise ValueError("an authenticated active benchmark user is required")
    return address, headers, me["id"]


def fixture_path(args):
    path = (args.fixture / "fixture.sqlite3").resolve(strict=True)
    return path.as_uri() + "?mode=ro"


def seed(args):
    _, _, owner = client(args)
    if args.owner and args.owner != owner:
        raise ValueError("authenticated benchmark user differs from expected owner")
    path = args.db.resolve(strict=True)
    if not any(path.is_relative_to(Path(p).resolve()) for p in (tempfile.gettempdir(), "/tmp")):
        raise ValueError("seed requires a disposable database in the system temp directory")
    db = sqlite3.connect(path.as_uri() + "?mode=rw", uri=True)
    try:
        db.execute("ATTACH DATABASE ? AS fixture", (fixture_path(args),))
        db.execute("BEGIN IMMEDIATE")
        if db.execute("SELECT 1 FROM memories LIMIT 1").fetchone():
            raise ValueError("seed requires an empty memories table")
        if not db.execute("SELECT 1 FROM users WHERE id=?", (owner,)).fetchone():
            raise ValueError("authenticated owner missing from target service database")
        # Use fixed timestamps, so replaying the same seed cannot change tie ordering.
        db.execute("""INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
                      SELECT r.id,r.key,r.date || char(10) || t.value,'project',?,r.collection,'memory','fact',
                             '2000-01-01 00:00:00','2000-01-01 00:00:00'
                      FROM fixture.records r JOIN fixture.texts t USING(value_id) ORDER BY r.rowid""", (owner,))
        count = db.execute("SELECT changes()").fetchone()[0]
        db.commit()
    finally:
        db.close()
    print(json.dumps({"seeded": count}))


class Recall:
    def __init__(self, address, headers, timeout):
        self.address, self.headers, self.timeout = address, headers.copy(), timeout
        self.sequence = 0

    def rpc(self, method, params):
        self.sequence += 1
        body = {"jsonrpc": "2.0", "id": self.sequence, "method": method, "params": params}
        data, sid = request(self.address, "POST", "/mcp", body, self.headers, time.monotonic() + self.timeout)
        if data.get("id") != self.sequence or "error" in data or "result" not in data:
            raise RuntimeError(f"MCP {method} failed")
        if sid:
            self.headers["Mcp-Session-Id"] = sid
        return data["result"]

    def connect(self):
        self.rpc("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                "clientInfo": {"name": "public-evidence-eval", "version": "1"}})
        request(self.address, "POST", "/mcp", {"jsonrpc": "2.0", "method": "notifications/initialized"},
                self.headers, time.monotonic() + self.timeout)
        if "recall_memory" not in {t["name"] for t in self.rpc("tools/list", {})["tools"]}:
            raise RuntimeError("recall_memory unavailable in active tool profile")

    def query(self, collection, question):
        result = self.rpc("tools/call", {"name": "recall_memory", "arguments": {
            "query": question, "collection": collection}})
        if result.get("isError"):
            raise RuntimeError("recall_memory returned an MCP tool error")
        payload = result.get("structuredContent")
        if payload is None:
            payload = json.loads(result["content"][0]["text"])
        if not isinstance(payload, dict) or not isinstance(payload.get("results"), list):
            raise ValueError("invalid recall_memory response")
        return payload["results"]

    def close(self):
        if "Mcp-Session-Id" in self.headers:
            request(self.address, "DELETE", "/mcp", None, self.headers, time.monotonic() + self.timeout)


def score(gold, results, mapping, owner):
    # Validate the entire raw result before taking the first 5 unique evidence units.
    ranked = []
    for row in results:
        rid = row["id"]
        if not isinstance(rid, str) or rid not in mapping or row.get("owner_id") != owner:
            raise ValueError("unexpected memory identity or ownership")
        if mapping[rid] not in ranked:
            ranked.append(mapping[rid])
    top = ranked[:5]
    hits = set(gold).intersection(top)
    rr = next((1.0 / rank for rank, evidence in enumerate(top, 1) if evidence in hits), 0.0)
    return top, len(hits) / len(gold) if gold else None, rr if gold else None


def summary(rows):
    scorable = [r for r in rows if r["gold"]]
    return {"questions": len(rows), "scorable": len(scorable), "without_gold": len(rows) - len(scorable),
            "missing_gold_references": sum(len(r["missing_gold"]) for r in rows),
            "errors": sum(bool(r["error"]) for r in rows),
            "empty_responses": sum(not r["error"] and not r["top5"] for r in rows),
            **{metric: sum(r[metric] for r in scorable) / len(scorable) if scorable else None
               for metric in ("recall_at_5", "mrr_at_5")}}


def run(args):
    address, headers, owner = client(args)
    db = sqlite3.connect(fixture_path(args), uri=True)
    mcp = Recall(address, headers, args.timeout)
    try:
        mcp.connect()
        rows = []
        prev = None
        query = """SELECT dataset,qid,collection,category,question,gold FROM questions
                   WHERE (? IS NULL OR dataset=?) ORDER BY dataset,collection,qid"""
        for dataset, qid, coll, category, question, gold_json in db.execute(query, (args.dataset, args.dataset)):
            if prev != coll:
                mapping = dict(db.execute("SELECT id,evidence FROM records WHERE collection=?", (coll,)))
                evidence = set(mapping.values())
                prev = coll
            gold = json.loads(gold_json)
            error = None
            try:
                result = mcp.query(coll, question)
                top, recall, rr = score(gold, result, mapping, owner)
                raw_ids = [r["id"] for r in result]
            except (OSError, ValueError, RuntimeError, KeyError, TypeError, IndexError) as exc:
                error = str(exc)[:240]
                raw_ids = []
                top, recall, rr = score(gold, [], mapping, owner)
            rows.append({"dataset": dataset, "qid": qid, "category": category, "gold": gold,
                         "missing_gold": sorted(set(gold) - evidence), "raw_result_ids": raw_ids,
                         "top5": top, "error": error,
                         "recall_at_5": recall, "mrr_at_5": rr})
        manifest = json.loads(db.execute("SELECT body FROM manifest").fetchone()[0])
        metrics = {d: summary([r for r in rows if r["dataset"] == d]) for d in sorted({r["dataset"] for r in rows})}
        manifest["fixture_sha256"] = digest_file(args.fixture / "fixture.sqlite3")
        output = {"fixture": manifest, "metrics": metrics, "rows": rows}
        with args.output.open("x", encoding="utf-8") as f:
            json.dump(output, f, ensure_ascii=False)
        print(json.dumps(metrics, indent=2))
        if any(m["errors"] for m in metrics.values()):
            raise RuntimeError("run contains query errors; see the saved report")
    finally:
        db.close()
        mcp.close()


def compare(args):
    a, b = [json.loads(p.read_text()) for p in (args.baseline, args.candidate)]
    def signature(report):
        rows = report["rows"]
        if not rows or any(row["error"] is not None for row in rows):
            raise ValueError("comparison requires nonempty runs without query errors")
        datasets = sorted({row["dataset"] for row in rows})
        metrics = {d: summary([r for r in rows if r["dataset"] == d]) for d in datasets}
        if metrics != report["metrics"]:
            raise ValueError("report metrics do not match per-question evidence")
        return [(row["dataset"], row["qid"], row["gold"]) for row in rows]

    if a["fixture"] != b["fixture"] or signature(a) != signature(b):
        raise ValueError("runs have different fixture or query populations")
    changes = {}
    for d in a["metrics"]:
        base, cand = a["metrics"][d], b["metrics"][d]
        changes[d] = {"baseline": base, "candidate": cand}
        for m in ("recall_at_5", "mrr_at_5"):
            delta = cand[m] - base[m]
            changes[d][m + "_pp"] = 100 * delta
            changes[d][m + "_relative_pct"] = 100 * delta / base[m] if base[m] else None
    print(json.dumps(changes, indent=2))


def evidence_metrics(rows, k):
    """Rows hold (gold set, evidence IDs in rank order). Repeated chunks use a slot."""
    scores = []
    for gold, ranked in rows:
        if gold:
            top = ranked[:k]
            hits = gold.intersection(top)
            rr = next((1 / rank for rank, ref in enumerate(top, 1) if ref in gold), 0.0)
            scores.append((len(hits) / len(gold), bool(hits), hits == gold, rr))
    names = ("coverage", "hit_any", "hit_all", "mrr")
    return {name: sum(score[i] for score in scores) / len(scores) if scores else None
            for i, name in enumerate(names)}


def slices(args):
    """Rescore a complete captured dataset. Gold and raw record identities come from the pinned fixture."""
    report = json.loads(args.report.read_text())
    datasets = set(report["metrics"])
    if not datasets or not datasets <= SOURCES.keys():
        raise ValueError("unknown or missing dataset")
    groups = defaultdict(list)
    with closing(sqlite3.connect(fixture_path(args), uri=True)) as db:
        manifest = json.loads(db.execute("SELECT body FROM manifest").fetchone()[0])
        if report["fixture"] != {**manifest, "fixture_sha256": digest_file(args.fixture / "fixture.sqlite3")}:
            raise ValueError("fixture differs from capture")
        expected = {(d, q): (coll, cat, set(json.loads(gold))) for d, q, coll, cat, gold
                    in db.execute("SELECT dataset,qid,collection,category,gold FROM questions") if d in datasets}
        identities = {rid: (coll, ref) for rid, coll, ref in db.execute("SELECT id,collection,evidence FROM records")}
    refs_by_collection = defaultdict(set)
    for coll, ref in identities.values():
        refs_by_collection[coll].add(ref)
    for row in report["rows"]:
        dataset, qid = row["dataset"], row["qid"]
        key = (dataset, qid)
        if key not in expected:
            raise ValueError(f"duplicate or unexpected question: {key}")
        collection, category, gold = expected.pop(key)
        if category != row["category"] or sorted(gold) != row["gold"]:
            raise ValueError(f"labels differ: {key}")
        if len(row["raw_result_ids"]) != len(set(row["raw_result_ids"])):
            raise ValueError(f"duplicate raw record: {key}")
        ranked = []
        for rid in row["raw_result_ids"]:
            if rid not in identities or identities[rid][0] != collection:
                raise ValueError(f"record outside question collection: {key}")
            ranked.append(identities[rid][1])
        unique = list(dict.fromkeys(ranked))
        if unique[:5] != row["top5"] or (row["error"] is not None and ranked):
            raise ValueError(f"raw ranks differ from capture: {key}")
        probe = (category == "5" if dataset == "locomo" else qid.endswith("_abs"))
        label = "abstention_probe" if probe else "answerable"
        missing = len(gold - refs_by_collection[collection])
        for group in ("all", label, f"category/{category}", f"category/{category}/{label}"):
            groups[dataset, group].append((gold, ranked, unique, row["error"], missing))
    if expected:
        raise ValueError("missing questions from captured dataset")
    output = {}
    for (dataset, group), records in sorted(groups.items()):
        result = {"questions": len(records), "scorable": sum(bool(g) for g, *_ in records),
                  "errors": sum(error is not None for _, _, _, error, _ in records),
                  "missing_gold_references": sum(n for _, _, _, _, n in records)}
        for k in (5, 10):
            result[f"gold_larger_than_{k}"] = sum(len(gold) > k for gold, *_ in records)
            result[f"fewer_than_{k}_raw_records"] = sum(len(ranked) < k for _, ranked, *_ in records)
            result[f"unique_evidence@{k}"] = evidence_metrics([(g, u) for g, _, u, _, _ in records], k)
            result[f"raw_records@{k}"] = evidence_metrics([(g, r) for g, r, _, _, _ in records], k)
        output.setdefault(dataset, {})[group] = result
    print(json.dumps({"protocol": report["fixture"]["protocol"], "fixture_sha256": report["fixture"]["fixture_sha256"],
                      "report_sha256": digest_file(args.report), "groups": output}, indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="action", required=True)
    prep = sub.add_parser("prepare")
    prep.add_argument("--cache", type=Path, required=True)
    seed_args = sub.add_parser("seed")
    seed_args.add_argument("--db", type=Path, required=True)
    seed_args.add_argument("--owner")
    run_args = sub.add_parser("run")
    run_args.add_argument("--output", type=Path, required=True)
    run_args.add_argument("--timeout", type=float, default=30)
    run_args.add_argument("--dataset", choices=list(SOURCES))
    for cmd in (seed_args, run_args):
        cmd.add_argument("--url", required=True)
    for cmd in (prep, seed_args, run_args):
        cmd.add_argument("--fixture", type=Path, required=True)
    diff = sub.add_parser("compare")
    diff.add_argument("--baseline", type=Path, required=True)
    diff.add_argument("--candidate", type=Path, required=True)
    sliced = sub.add_parser("slices", help="Local evidence coverage, any/all and MRR by question type and refusal label")
    sliced.add_argument("--report", type=Path, required=True)
    sliced.add_argument("--fixture", type=Path, required=True)
    args = parser.parse_args()
    {"prepare": prepare, "seed": seed, "run": run, "compare": compare, "slices": slices}[args.action](args)


if __name__ == "__main__":
    main()
