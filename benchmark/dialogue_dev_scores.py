"""Score the frozen dev split from actual local reader receipts.

python -m benchmark.dialogue_dev_scores --corpus DIR --run DIR --output FILE
"""
import argparse
from collections import Counter, defaultdict
from datetime import date
import json
from pathlib import Path
import re

from .factual_answer_quality import digest, normalize
from .public_reader import fingerprint, selection_valid


MONTHS = {name: n for names in (
    "января февраля марта апреля мая июня июля августа сентября октября ноября декабря",
    "january february march april may june july august september october november december",
) for n, name in enumerate(names.split(), 1)}


def calendar_date(text):
    text = normalize(text).strip(".")
    parts = re.fullmatch(r"(\d{4})-(\d\d)-(\d\d)", text)
    if parts:
        y, m, d = parts.groups()
    else:
        parts = re.fullmatch(r"(\d{1,2})\.(\d{1,2})\.(\d{4})", text)
        if parts:
            d, m, y = parts.groups()
        else:
            parts = re.fullmatch(r"(\d{1,2}) ([^\W\d_]+) (\d{4})(?: г(?:ода)?)?", text)
            if parts:
                d, month, y = parts.groups()
            else:
                parts = re.fullmatch(r"([a-z]+) (\d{1,2}),? (\d{4})", text)
                if not parts:
                    return None
                month, d, y = parts.groups()
            m = MONTHS.get(month, 0)
    try:
        return date(int(y), int(m), int(d))
    except ValueError:
        return None


def date_error(expected, prediction):
    """Signed difference in days; N/A for ambiguity, unsupported form or a non-answer."""
    if not isinstance(prediction, str):
        return None
    if "-" in expected:
        day = calendar_date(prediction)
        return None if day is None else (day - date.fromisoformat(expected)).days
    match = re.fullmatch(r"(-?\d+)(?:\s+(?:день|дня|дней|days?))?[.]?", normalize(prediction))
    return int(match[1]) - int(expected) if match else None


def load_dev(corpus):
    manifest = json.loads((corpus / "manifest.json").read_text())
    for name in ("gold.jsonl", "visible.jsonl"):
        if digest(corpus / name) != manifest["files"][name]["sha256"]:
            raise ValueError(f"corpus digest differs for {name}")
    labels = {}
    for line in (corpus / "gold.jsonl").read_text().splitlines():
        gold = json.loads(line)
        if gold["split"] != "dev":
            continue
        if gold["id"] in labels:
            raise ValueError("duplicate dev label")
        labels[gold["id"]] = gold
    pairs = defaultdict(list)
    for g in labels.values():
        pairs[g["pair"]].append(g["variant"])
    if len(pairs) != 48 or any(sorted(v) != ["a", "b"] for v in pairs.values()):
        raise ValueError("expected 48 complete dev pairs")
    cases = {}
    with (corpus / "visible.jsonl").open() as stream:
        for line in stream:
            row = json.loads(line)
            if row["id"] in labels:
                if row["id"] in cases:
                    raise ValueError("duplicate visible case")
                cases[row["id"]] = row
    if cases.keys() != labels.keys():
        raise ValueError("incomplete dev corpus")
    return labels, cases


def score(gold, visible, bundle, receipt):
    cid = gold["id"]
    body, ids = bundle["packet"], bundle["message_ids"]
    messages = {m["key"]: m for m in visible["messages"]}
    records = body["records"]
    if (cid != visible["id"] or cid != bundle["id"] or cid != receipt["id"]
            or receipt["context_sha256"] != fingerprint(body)
            or set(body) != {"question", "question_date", "records"}
            or body["question"] != visible["question"] or body["question_date"] != visible["question_date"]
            or not 0 < len(ids) <= 6 or len(ids) != len(set(ids)) or len(ids) != len(records)):
        raise ValueError(f"invalid packet identity, question, date or source count: {cid}")
    source = {}
    fully_visible = set()
    for i, (mid, record) in enumerate(zip(ids, records, strict=True), 1):
        m = messages.get(mid)
        key = f"R{i}"
        if m is None or record != {"key": key, "value": f"{m['date']}\n{m['role']}: {m['text'][:1200]}"}:
            raise ValueError(f"packet message differs from scoped visible input: {cid}/{key}")
        source[key] = mid
        if len(m["text"]) <= 1200:
            fully_visible.add(mid)
    try:
        reply = json.loads(receipt["raw"])
    except json.JSONDecodeError:
        reply = None
    valid = receipt["stop"] == "stop" and selection_valid(reply, list(source))
    if receipt["valid"] is not valid or receipt["reply"] != reply:
        raise ValueError(f"receipt disagrees with raw reply: {cid}")
    status = reply["status"] if valid else "invalid"
    answer = reply["answer"] if valid else None
    selected = {source[k] for k in reply["source_keys"]} if valid else set()
    unknown_refs = []
    if isinstance(reply, dict) and isinstance(reply.get("source_keys"), list):
        unknown_refs = [k for k in reply["source_keys"] if isinstance(k, str) and k not in source]
    evidence = set(gold["evidence"])
    if not evidence <= messages.keys():
        raise ValueError(f"gold expects access outside scoped visible input: {cid}")
    correct = status == gold["status"] and (
        status != "answer" or normalize(answer) in {normalize(x) for x in gold["answers"]})
    complete = evidence <= fully_visible if evidence else None
    citations = valid and selected == evidence and evidence <= fully_visible
    return dict(id=cid, pair=gold["pair"], variant=gold["variant"], family=gold["family"],
                question_date=visible["question_date"], expected_status=gold["status"], status=status,
                expected_answers=gold["answers"], answer=answer, status_value=correct,
                selected=sorted(selected), expected_sources=sorted(evidence), out_of_packet_refs=unknown_refs,
                complete_gold_visible=complete, strict=correct and citations,
                date_delta_days=(date_error(gold["answers"][0], answer) if gold["family"] == 6 else None))


def summarize(rows):
    pairs = defaultdict(list)
    for row in rows:
        pairs[row["pair"]].append(row)
    pairs_passed = [p for p, rs in pairs.items() if all(r["strict"] for r in rs)]
    matrix = {state: dict(Counter(r["status"] for r in rows if r["expected_status"] == state))
              for state in ("answer", "unknown", "conflict")}
    unknown = matrix["unknown"].get("unknown", 0)
    predicted = sum(r["status"] == "unknown" for r in rows)
    expected = sum(matrix["unknown"].values())
    dates = [r for r in rows if r["family"] == 6]
    return dict(variants=len(rows), pairs=len(pairs), status_matrix=matrix,
                status_value=sum(r["status_value"] for r in rows), strict=sum(r["strict"] for r in rows),
                pairs_strict=len(pairs_passed), pairs_strict_ids=sorted(pairs_passed),
                refusal=dict(correct=unknown, predicted=predicted, expected=expected,
                             recall=unknown / expected if expected else None,
                             precision=unknown / predicted if predicted else None,
                             false_on_answer=matrix["answer"].get("unknown", 0),
                             false_on_conflict=matrix["conflict"].get("unknown", 0),
                             answered_when_unknown=matrix["unknown"].get("answer", 0)),
                evidence=dict(complete=sum(r["complete_gold_visible"] is True for r in rows),
                              annotated=sum(r["complete_gold_visible"] is not None for r in rows),
                              answered_with_missing_gold=sum(r["status"] == "answer" and
                                                             r["complete_gold_visible"] is False for r in rows),
                              invalid_source_keys=sum(len(r["out_of_packet_refs"]) for r in rows)),
                dates=dict(questions=len(dates), strict=sum(r["strict"] for r in dates),
                           strict_value=sum(r["status_value"] for r in dates),
                           equivalent=sum(r["date_delta_days"] == 0 for r in dates),
                           off_by_one=sum(r["date_delta_days"] in (-1, 1) for r in dates),
                           unparsed=sum(r["date_delta_days"] is None for r in dates),
                           pairs_both_equivalent=sum(all(r["date_delta_days"] == 0 for r in rs)
                                                     for rs in pairs.values() if rs[0]["family"] == 6)))


def evaluate(corpus, run):
    labels, cases = load_dev(corpus)
    bundles = json.loads((run / "packets.json").read_text())
    manifest = json.loads((run / "manifest.json").read_text())
    if (manifest["packets_sha256"] != fingerprint(bundles) or manifest["questions"] != len(labels)
            or manifest["corpus_manifest_sha256"] != digest(corpus / "manifest.json")
            or (manifest["top_k"], manifest["max_text_chars"]) != (6, 1200)):
        raise ValueError("reader manifest disagrees with corpus or packets")
    if (len(bundles) != len(labels) or {p["id"] for p in bundles} != labels.keys()
            or {p.stem for p in (run / "results").glob("*.json")} != labels.keys()):
        raise ValueError("expected exactly one packet and receipt per dev variant")
    rows = []
    for bundle in bundles:
        cid = bundle["id"]
        receipt = json.loads((run / "results" / f"{cid}.json").read_text())
        rows.append(score(labels[cid], cases[cid], bundle, receipt))
    rows.sort(key=lambda r: (r["pair"], r["variant"]))
    return {"corpus_manifest_sha256": digest(corpus / "manifest.json"), "packets_sha256": digest(run / "packets.json"),
            "reader_manifest_sha256": digest(run / "manifest.json"), "scorer_sha256": digest(__file__),
            "summary": summarize(rows), "rows": rows}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("corpus", "run", "output"):
        parser.add_argument("--" + flag, type=Path, required=True)
    args = parser.parse_args()
    scored = evaluate(args.corpus, args.run)
    args.output.write_text(json.dumps(scored, ensure_ascii=False, indent=2) + "\n")
    print(json.dumps(scored["summary"], ensure_ascii=False, indent=2))
