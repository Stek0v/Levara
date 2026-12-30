"""Run the public local reader on the dev half of the frozen paired dialogue corpus."""
import argparse
from collections import Counter
from contextlib import closing
from functools import lru_cache, partial
import json
from pathlib import Path
import re
import sqlite3

import nltk
from nltk.stem.snowball import EnglishStemmer, RussianStemmer
import requests

from . import public_reader as reader

RU, EN = RussianStemmer(), EnglishStemmer()
CHAR_LIMIT = 1200
TOP_K = 6


@lru_cache(maxsize=32768)
def stem(token):
    return (RU if re.search("[а-яё]", token) else EN).stem(token)


def terms(text):
    return [stem(word) for word in re.findall(r"[^\W_]+", text.casefold()) if len(word) >= 2 or word.isdigit()]


def select_packet(case):
    messages = case["messages"]
    query = " OR ".join(f'"{term}"' for term in sorted(set(terms(case["question"]))) if term)
    with closing(sqlite3.connect(":memory:")) as db:
        db.execute("CREATE VIRTUAL TABLE turns USING fts5(words)")
        # Index only what can be shown. A match beyond a visible boundary cannot earn a rank.
        db.executemany("INSERT INTO turns(rowid,words) VALUES (?,?)", (
            (i, " ".join(terms(f"{m['date']} {m['role']} {m['text'][:CHAR_LIMIT]}"))) for i, m in enumerate(messages)
        ))
        hits = db.execute("SELECT rowid FROM turns WHERE turns MATCH ? ORDER BY rank,rowid LIMIT ?",
                          (query, TOP_K)).fetchall() if query else []
    records, keys = [], []
    for i, (idx,) in enumerate(hits, 1):
        m = messages[idx]
        keys.append(m["key"])
        records.append({"key": f"R{i}", "value": f"{m['date']}\n{m['role']}: {m['text'][:CHAR_LIMIT]}"})
    return {"id": case["id"], "packet": {"records": records, "question": case["question"],
                                         "question_date": case["question_date"]}, "message_ids": keys}


def dev_packets(corpus):
    manifest = json.loads((corpus / "manifest.json").read_text())
    for name in ("visible.jsonl", "gold.jsonl"):
        if reader.digest(corpus / name) != manifest["files"][name]["sha256"]:
            raise ValueError(f"corpus file checksum differs: {name}")
    packets, pairs = [], Counter()
    with (corpus / "visible.jsonl").open() as visible, (corpus / "gold.jsonl").open() as labels:
        for line, metadata in zip(visible, labels, strict=True):
            label = json.loads(metadata)
            if label["split"] != "dev":
                continue
            case = json.loads(line)
            if case["id"] != label["id"]:
                raise ValueError("mismatched dev case ID")
            pairs[label["pair"]] += 1
            packets.append(select_packet(case))
    if len(pairs) != 48 or set(pairs.values()) != {2} or len({p["id"] for p in packets}) != 96:
        raise ValueError("expected 48 distinct complete dev pairs")
    return packets


def save(path, obj):
    tmp = path.with_suffix(".tmp")
    tmp.write_text(reader.serialized(obj))
    tmp.replace(path)


def run(args):
    packets = dev_packets(args.corpus)
    generate = reader.generate
    url = reader.loopback(args.url)
    with requests.Session() as session:
        session.trust_env = False
        manifest = {"questions": len(packets), "model": args.model, "model_digest": reader.model_info(session, url, args.model),
                    "options": reader.OPTIONS, "prompt_sha256": reader.fingerprint(reader.EVIDENCE_PROMPT),
                    "packets_sha256": reader.fingerprint(packets), "code_sha256": reader.digest(__file__),
                    "reader_sha256": reader.digest(reader.__file__), "corpus_manifest_sha256": reader.digest(args.corpus / "manifest.json"),
                    "nltk": nltk.__version__, "sqlite": sqlite3.sqlite_version, "top_k": TOP_K, "max_text_chars": CHAR_LIMIT}
        if getattr(args, "reader", "baseline") in ("calendar", "evidence", "evidence-recheck"):
            from . import evidence_dates, evidence_reader
            manifest.update(policy=args.reader, evidence_sha256=reader.digest(evidence_reader.__file__),
                            calendar_sha256=reader.digest(evidence_dates.__file__))
            if args.reader == "calendar":
                generate = partial(evidence_reader.generate, calendar_only=True)
            else:
                review_model = args.review_model or args.model
                generate = partial(evidence_reader.generate, review_model=review_model)
                if args.reader == "evidence-recheck":
                    generate = partial(evidence_reader.recheck_refusal, review_model=review_model)
                    manifest["recheck_prompt_sha256"] = reader.fingerprint(evidence_reader.RECHECK_PROMPT)
                manifest.update(review_model=review_model, review_digest=reader.model_info(session, url, review_model),
                                review_options=evidence_reader.REVIEW_OPTIONS,
                                proof_prompt_sha256=reader.fingerprint(evidence_reader.PROMPT))
        args.output.mkdir(exist_ok=True, parents=True)
        meta = args.output / "manifest.json"
        source = args.output / "packets.json"
        if meta.exists():
            if json.loads(meta.read_text()) != manifest or json.loads(source.read_text()) != packets:
                raise ValueError("existing run has a different cohort, code, model or configuration")
        else:
            if any(args.output.iterdir()):
                raise ValueError("expected empty output directory")
            save(source, packets)
            save(meta, manifest)
        results = args.output / "results"
        results.mkdir(exist_ok=True)
        for i, p in enumerate(packets, 1):
            path = results / (p["id"] + ".json")
            context_hash = reader.fingerprint(p["packet"])
            if path.exists():
                old = json.loads(path.read_text())
                if old["context_sha256"] != context_hash or old["id"] != p["id"]:
                    raise ValueError("cached reply belongs to a different packet")
            else:
                reply = generate(session, url, args.model, p["packet"])
                save(path, {"id": p["id"], "context_sha256": context_hash, **reply})
            print(f"{i}/{len(packets)} {p['id']}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("corpus", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--url", required=True)
    parser.add_argument("--review-model", help="Local premise checker model (defaults to the answer reader)")
    parser.add_argument("--reader", choices=("baseline", "calendar", "evidence", "evidence-recheck"), default="baseline")
    parser.add_argument("--model", default="qwen2.5:1.5b")
    run(parser.parse_args())
