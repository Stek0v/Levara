"""Blind claim-level audit of native reader outputs. See native_api_grounding.md."""
import argparse
from collections import Counter
from hashlib import sha256
import json
from pathlib import Path
import re
from zipfile import ZipFile

if __package__:
    from .native_api_quality import dated, score
else:
    import sys
    sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
    from benchmark.native_api_quality import dated, score

DISPOSITIONS = {"answer", "unknown", "conflict"}
VERDICTS = {"supported", "wrong_value", "wrong_entity_property", "wrong_time",
            "missing_link", "missing_conflict_side", "unsupported_addition",
            "misleading_refusal", "insufficient_citation", "other"}
REFUSAL = ("Недостаточно подтвержденного контекста для надежного ответа. "
           "Уточните запрос или добавьте больше данных.")


def unique_keys(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key {key!r}")
        result[key] = value
    return result


def load(path):
    archive, sep, member = str(path).partition("!")
    if sep:
        with ZipFile(archive) as z:
            data = z.read(member)
    else:
        data = Path(path).read_bytes()
    return json.loads(data, object_pairs_hook=unique_keys)


def write(path, data):
    path.write_text(json.dumps(data, indent=2, ensure_ascii=False, sort_keys=True) + "\n")


def packet_id(packet):
    data = json.dumps(packet, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
    return sha256(data.encode()).hexdigest()


def project(question, raw, native, corpus=()):
    """Strip model, gold, timing and physical IDs. Keep all contrary context visible."""
    if not native["executed"] or not native["scope_ok"] or native["status"] not in DISPOSITIONS:
        return None, "invalid_response"
    body = raw["http"]["body"]
    sources = {c["id"]: c["metadata"]["text"] for c in body["chunks"]}
    ids = body["evidence_ids"]
    if len(set(ids)) != len(ids) or len(sources) != len(body["chunks"]) or any(i not in sources for i in ids):
        return None, "invalid_inventory"
    docs = [sources[i] for i in ids]
    answer = body["answer"].strip()
    if not answer or not docs:
        return None, "invalid_response"
    numbers = sorted({int(n) for n in re.findall(r"\[(\d+)\]", answer)})
    if any(n < 1 or n > len(docs) for n in numbers):
        return None, "invalid_reference"
    if "cited_evidence_ids" in body:
        stated = body["cited_evidence_ids"]
        if (not isinstance(stated, list) or not all(isinstance(i, str) for i in stated)
                or sorted(ids[n-1] for n in numbers) != sorted(stated)):
            return None, "invalid_reference"
    claims = []
    claim_numbers = set()
    if "answer_claims" in body:
        if not isinstance(body["answer_claims"], list):
            return None, "invalid_excerpt"
        for claim in body["answer_claims"]:
            if not isinstance(claim, dict) or not isinstance(claim.get("text"), str) or not claim["text"].strip():
                return None, "invalid_excerpt"
            citations = claim.get("citations")
            if not isinstance(citations, list) or not citations:
                return None, "invalid_excerpt"
            excerpts = []
            for cite in citations:
                if not isinstance(cite, dict):
                    return None, "invalid_excerpt"
                source, quote = cite.get("source_id"), cite.get("quote")
                if source not in ids or not isinstance(quote, str) or not quote.strip() or quote not in sources[source]:
                    return None, "invalid_excerpt"
                n = ids.index(source) + 1
                claim_numbers.add(n)
                excerpts.append([n, quote])
            claims.append({"text": claim["text"], "excerpts": excerpts})
        if claim_numbers != set(numbers):
            return None, "invalid_excerpt"
    return {"question": question, "answer": answer, "sources": docs,
            "references": numbers, "claims": claims,
            "outside_packet": [text for text in corpus if text not in docs]}, None


def prepare(visible, gold, arms):
    index, blind = {}, {}
    corpus = {}
    for source in visible["sources"]:
        corpus.setdefault(source["owner"], []).append(dated(source))
    for name, raw in arms.items():
        rows = []
        scored = score(raw, visible, gold)
        for q, r, native in zip(visible["questions"], raw["rows"], scored["rows"], strict=True):
            p, auto = project(q["text"], r, native, corpus.get(q["owner"], []))
            if p is not None:
                if (native["status"] == "unknown" and native["valid_citations"] and
                        p["answer"] == REFUSAL and not p["references"] and not p["claims"]):
                    auto = "canonical_refusal"
                elif native["expected"] in {"answer", "conflict"} and not p["references"]:
                    auto = "missing_citation"
                elif native["expected"] == "conflict" and len(p["references"]) < 2:
                    auto = "missing_conflict_side"
            blind_id = None
            if auto is None:
                blind_id = packet_id(p)
                blind[blind_id] = p
            rows.append({"id": q["id"], "expected": native["expected"], "status": native["status"],
                         "strict": native["strict"], "status_ok": native["status_ok"],
                         "auto": auto, "blind_id": blind_id})
        index[name] = rows
    return index, blind


def adjudicate(index, reviews):
    required = {r["blind_id"] for rows in index.values() for r in rows if r["blind_id"]}
    if required != set(reviews):
        raise ValueError(f"need exact blind IDs (missing {len(required-set(reviews))}, extra {len(set(reviews)-required)})")
    for key, review in reviews.items():
        if (not isinstance(review, dict) or review.get("disposition") not in DISPOSITIONS
                or review.get("verdict") not in VERDICTS or not isinstance(review.get("reason"), str)
                or not review["reason"].strip()):
            raise ValueError(f"incomplete review for {key}")
    report = {}
    for arm, rows in index.items():
        scored = []
        for r in rows:
            disposition, reason = None, r["auto"]
            if reason == "canonical_refusal":
                disposition, reason = "unknown", "supported"
            elif not reason:
                review = reviews[r["blind_id"]]
                disposition, reason = review["disposition"], review["verdict"]
            if reason == "supported" and disposition != r["expected"]:
                reason = "wrong_disposition"
            grounded = reason == "supported"
            scored.append(dict(r, disposition=disposition, result=reason, grounded=grounded,
                               grounded_with_status=grounded and r["status_ok"]))
        def counts(items):
            return {"n": len(items), **{k: sum(row[k] for row in items) for k in ("strict", "grounded", "grounded_with_status")},
                    "reasons": dict(Counter(row["result"] for row in items))}
        report[arm] = {"total": counts(scored), "classes": {e: counts([r for r in scored if r["expected"] == e])
                                                            for e in sorted(DISPOSITIONS)}, "rows": scored}
    return report


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    subs = cli.add_subparsers(dest="command", required=True)
    make = subs.add_parser("prepare")
    for k in ("visible", "gold", "out"):
        make.add_argument("--" + k, required=True)
    make.add_argument("--arm", action="append", required=True, metavar="NAME=RAW_JSON")
    finish = subs.add_parser("score")
    for k in ("index", "reviews", "out"):
        finish.add_argument("--" + k, required=True)
    args = cli.parse_args()
    if args.command == "score":
        write(Path(args.out), adjudicate(load(args.index), load(args.reviews)))
        return
    arms = {}
    for arg in args.arm:
        name, path = arg.split("=", 1)
        if not name or name in arms:
            cli.error("each arm needs a unique nonempty name")
        arms[name] = load(path)
    index, blind = prepare(load(args.visible), load(args.gold), arms)
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    write(out / "blind.json", blind)
    write(out / "index.json", index)
    print(f"{len(blind)} unique drafts to review, {sum(map(len,index.values()))} observations")


if __name__ == "__main__":
    main()
