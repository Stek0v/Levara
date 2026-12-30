"""Audit whole annotated texts in ranked public pools, with a gold-assisted five-record packing diagnostic."""
import argparse
from collections import defaultdict
from contextlib import closing
import json
from pathlib import Path
import sqlite3

from . import memory_retrieval_public as public
from .public_reader import fingerprint
from .public_reader_context import pack
from .public_reader_neighbors import prompt_tokens


def required_chunks(history, corpus):
    """Physical record IDs overlapping any character of a marked turn, for each session occurrence."""
    labels = set(history["answer_session_ids"])
    records = iter(corpus)
    required = set()
    unmarked = []
    found = set()
    for occurrence, (sid, date, turns) in enumerate(zip(history["haystack_session_ids"], history["haystack_dates"],
                                                         history["haystack_sessions"], strict=True)):
        lines, spans = [], []
        offset = 0
        for turn in turns:
            prefix = f"{turn['role']}: "
            line = prefix + turn["content"]
            if sid in labels and turn.get("has_answer") is True:
                if not turn["content"]:
                    raise ValueError("empty annotated turn")
                spans.append((offset + len(prefix), offset + len(line)))
            lines.append(line)
            offset += len(line) + 1
        if sid in labels:
            found.add(sid)
            if not spans:
                unmarked.append(occurrence)
        text = "\n".join(lines)
        for start in range(0, len(text), 4096):
            rid, ref, value = next(records)
            if (ref, value) != (sid, date + "\n" + text[start:start + 4096]):
                raise ValueError("session text or physical chunk identity differs from fixture")
            if any(first < start + 4096 and last > start for first, last in spans):
                required.add(rid)
    if next(records, None) is not None or found != labels:
        raise ValueError("incomplete or excess session occurrences")
    return None if unmarked or not required else required


def check_ids(ids, allowed, limit):
    if len(ids) > limit or len(ids) != len(set(ids)) or not set(ids) <= allowed:
        raise ValueError("duplicate, unscoped or oversized ranked pool")


def pool_result(ids, required, token_cap, count_tokens):
    if required is None:
        return None
    witness = [rid for rid in ids if rid in required]
    full = len(witness) == len(required)
    slots = full and len(witness) <= 5
    tokens = count_tokens(witness) if slots else None
    return {"full": full, "slots_fit": slots, "rank_order_witness_fit": slots and tokens <= token_cap,
            "witness_tokens": tokens, "missing": sorted(required - set(witness))}


def summarize(rows):
    groups = defaultdict(list)
    for row in rows:
        if row["group"] != "abstention":
            groups[row["dataset"] + "/" + row["group"]].append(row)
            groups["all_answerable"].append(row)
    summary = {}
    for group, cases in groups.items():
        known = [c for c in cases if c["metrics"]["sql5"] is not None]
        metrics = {}
        for name in cases[0]["metrics"]:
            vs = [c["metrics"][name] for c in known]
            metrics[name] = {"full": sum(v["full"] for v in vs), "slots_fit": sum(v["slots_fit"] for v in vs),
                             "witness_fit": sum(v["rank_order_witness_fit"] for v in vs),
                             "gains_vs_sql5": [c["qid"] for c in known if c["metrics"][name]["full"]
                                               and not c["metrics"]["sql5"]["full"]],
                             "losses_vs_sql5": [c["qid"] for c in known if not c["metrics"][name]["full"]
                                                and c["metrics"]["sql5"]["full"]]}
        summary[group] = {"n": len(cases), "labelled": len(known), "metrics": metrics}
    return summary


def evaluate(baseline, fixture, cache, report, ranks, tokenizer_path):
    from tokenizers import Tokenizer

    run = baseline / "run"
    manifest = json.loads((run / "manifest.json").read_text())
    cases = json.loads((run / "cases.json").read_text())
    archive = json.loads((baseline / "visible-evidence.json").read_text())
    rank = json.loads(ranks.read_text())
    fixture_path = (fixture / "fixture.sqlite3").resolve(strict=True)
    fixture_hash = public.digest_file(fixture_path)
    if (rank["cases_sha256"] != fingerprint(cases) or manifest["cases_sha256"] != rank["cases_sha256"]
            or rank["fixture_sha256"] != fixture_hash or archive["fixture_sha256"] != fixture_hash
            or rank["capture_sha256"] != manifest["capture_sha256"] or public.digest_file(report) != rank["capture_sha256"]):
        raise ValueError("rank file, original capture, fixture or frozen cohort differs")
    captured = {(r["dataset"], r["qid"]): r for r in json.loads(report.read_text())["rows"]}
    expected = {(c["dataset"], c["qid"]) for c in cases}
    by_id = {(r["dataset"], r["qid"]): r for r in rank["rows"]}
    if set(by_id) != expected or len(rank["rows"]) != len(cases) or len(expected) != len(cases):
        raise ValueError("ranked pool does not match the frozen cohort")
    prev = {(r["dataset"], r["qid"]): r["full_annotation_text_in_raw5"] for r in archive["cases"]}
    tokenizer = Tokenizer.from_file(str(tokenizer_path))
    rows = []
    # Restrict raw histories to this cohort; they are consumed only by this post-ranking annotation audit.
    wanted = {qid for d, qid in expected if d == "longmemeval"}
    histories = {h["question_id"]: h for h in public.json_items(public.cached_source(cache, "longmemeval"))
                 if h["question_id"] in wanted}
    with closing(sqlite3.connect(fixture_path.as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        for i, case in enumerate(cases):
            ds, qid = key = (case["dataset"], case["qid"])
            coll, question = db.execute("SELECT collection,question FROM questions WHERE dataset=? AND qid=?", key).fetchone()
            corpus = db.execute("SELECT id,evidence,value FROM corpus WHERE collection=? ORDER BY key", (coll,)).fetchall()
            values = {rid: value for rid, _, value in corpus}
            sql, fts = by_id[key]["sql_ids"], by_id[key]["fts_ids"]
            cap = json.loads((run / f"{i:04}-retrieved.json").read_text())["tokens_in"]
            def count(ids):
                records, _ = pack([(rid, values[rid]) for rid in ids])
                return prompt_tokens(tokenizer, question, case["question_date"], records)
            check_ids(sql, values.keys(), 20)
            check_ids(fts, values.keys(), 40)
            if (sql != captured[key]["raw_result_ids"][:20] or sql[:5] != case["retrieved_ids"]
                    or count(sql[:5]) != cap or question != case["question"]):
                raise ValueError(f"SQL baseline or token count differs for {key}")
            group = case["group"]
            required = None
            if group != "abstention":
                if ds == "longmemeval":
                    required = required_chunks(histories[qid], corpus)
                else:
                    tokens = dict(zip(case["oracle_ids"], case["oracle"], strict=True))
                    source = {ref: rid for rid, ref, value in corpus if ref in tokens and tokens[ref]["value"] == value}
                    if set(source) != set(case["gold_refs"]):
                        raise ValueError("original LoCoMo turn or content missing")
                    required = set(source.values())
            pools = {**{f"sql{k}": sql[:k] for k in (5, 10, 20)}, **{f"fts{k}": fts[:k] for k in (5, 10, 20, 40)}}
            metrics = {name: pool_result(ids, required, cap, count) for name, ids in pools.items()}
            if group != "abstention":
                baseline_full = metrics["sql5"]["full"] if required is not None else None
                if baseline_full is not prev[key]:
                    raise ValueError(f"archived full-text status differs for {key}")
            rows.append({"dataset": ds, "qid": qid, "group": group, "token_cap": cap, "metrics": metrics,
                         "required_physical_ids": sorted(required) if required is not None else None,
                         "pool_sizes": {name: len(ids) for name, ids in pools.items()}})
    return {"ranked_sha256": public.digest_file(ranks), "fixture_sha256": fixture_hash,
            "cases_sha256": rank["cases_sha256"], "tokenizer_sha256": public.digest_file(tokenizer_path),
            "audit_sha256": public.digest_file(Path(__file__)), "summary": summarize(rows), "rows": rows}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("baseline", "fixture", "cache", "report", "ranks", "tokenizer", "output"):
        parser.add_argument("--" + key, type=Path, required=True)
    args = parser.parse_args()
    output = evaluate(args.baseline, args.fixture, args.cache, args.report, args.ranks, args.tokenizer)
    with args.output.open("x") as f:
        json.dump(output, f, indent=2, ensure_ascii=False)
        f.write("\n")
