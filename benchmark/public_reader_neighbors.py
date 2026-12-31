"""Replace one lower-ranked record with a physical neighbor under the frozen Qwen prompt budget."""
import argparse
from contextlib import closing
import json
from pathlib import Path
import re
import sqlite3
from time import perf_counter

from . import memory_retrieval_public as public
from .public_reader import EVIDENCE_PROMPT, fingerprint, packet, serialized
from .public_reader_context import pack


def prompt_tokens(tokenizer, question, date, rows):
    body = packet({"question": question, "question_date": date, "retrieved": rows}, "retrieved")
    user = json.dumps(body, ensure_ascii=False)
    # Qwen2.5 Ollama chat template for one system and one user message, without tools.
    chat = f"<|im_start|>system\n{EVIDENCE_PROMPT}<|im_end|>\n<|im_start|>user\n{user}<|im_end|>\n<|im_start|>assistant\n"
    return len(tokenizer.encode(chat, add_special_tokens=False).ids)


def session_positions(history):
    # The fixture physically chunks each occurrence separately. A session ID or
    # date alone can identify more than one occurrence in LongMemEval.
    positions = []
    for i, turns in enumerate(history["haystack_sessions"]):
        length = sum(len(t["role"]) + 2 + len(t["content"]) for t in turns) + max(0, len(turns)-1)
        positions.extend([i] * ((length + 4095) // 4096))
    return positions


def choose(question, ids, corpus, sessions, count):
    """corpus is one authorized collection in physical order, with (id, ref, value) rows."""
    by_id = {rid: i for i, (rid, _, _) in enumerate(corpus)}
    if len(sessions) != len(corpus) or len(ids) > 5 or len(ids) != len(set(ids)) or not set(ids) <= by_id.keys():
        raise ValueError("unscoped, duplicate or misaligned source records")

    def visible(rows):
        return pack([(rid, corpus[by_id[rid]][2]) for rid in rows])[0]

    baseline_tokens = count(visible(ids))
    # Keep the best three physical hits in place. Rank adjacent candidates by
    # distinct question-term overlap, then by anchor rank, then forward before backward.
    terms = set(re.findall(r"\w+", question.casefold())) - set(
        "a an the of for to in on at i my me did does do is are was were have has had "
        "and or what which who how when where why with from that it s".split())
    candidates = []
    for rank, anchor in enumerate(ids[:3]):
        pos = by_id[anchor]
        for direction, offset in enumerate((1, -1)):
            j = pos + offset
            if not (0 <= j < len(corpus)) or sessions[j] != sessions[pos]:
                continue
            rid, _, value = corpus[j]
            if rid in ids:
                continue
            overlap = len(terms.intersection(re.findall(r"\w+", value.casefold())))
            candidates.append((-overlap, rank, direction, rid, anchor, offset))

    for _, _, _, rid, anchor, offset in sorted(candidates):
        for slot in reversed(range(3, len(ids))):
            trial = [*ids]
            trial[slot] = rid
            tokens = count(visible(trial))
            if tokens <= baseline_tokens:
                return trial, baseline_tokens, tokens, [{"id": rid, "anchor_id": anchor, "offset": offset}]
    return list(ids), baseline_tokens, baseline_tokens, []


def prepare(baseline, fixture, cache, report, tokenizer_path, output):
    from tokenizers import Tokenizer

    path = (fixture / "fixture.sqlite3").resolve(strict=True)
    source = json.loads((baseline / "cases.json").read_text())
    manifest = json.loads((baseline / "manifest.json").read_text())
    baseline_hash = fingerprint(source)
    if manifest["cases_sha256"] != baseline_hash or manifest["questions"] != len(source):
        raise ValueError("baseline case identity mismatch")
    if public.digest_file(report) != manifest["capture_sha256"]:
        raise ValueError("baseline capture hash mismatch")
    fixture_hash = public.digest_file(path)
    if json.loads(report.read_bytes())["fixture"]["fixture_sha256"] != fixture_hash:
        raise ValueError("fixture hash mismatch")
    if manifest["prompt_sha256"] != fingerprint(EVIDENCE_PROMPT) or manifest["model"] != "qwen2.5:1.5b":
        raise ValueError("unexpected baseline reader or prompt")
    targets = {c["qid"] for c in source if c["dataset"] == "longmemeval"}
    positions = {h["question_id"]: session_positions(h)
                 for h in public.json_items(public.cached_source(cache, "longmemeval")) if h["question_id"] in targets}
    tokenizer = Tokenizer.from_file(str(tokenizer_path))
    cases, audit = [], []
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        for i, case in enumerate(source):
            start = perf_counter()
            dataset, qid = case["dataset"], case["qid"]
            scope = db.execute("SELECT collection,question FROM questions WHERE dataset=? AND qid=?", (dataset, qid)).fetchone()
            if not scope or scope[1] != case["question"]:
                raise ValueError(f"unknown question or scope for {qid}")
            corpus = db.execute("SELECT id,evidence,value FROM corpus WHERE collection=? ORDER BY key", (scope[0],)).fetchall()
            by_id = {rid: (ref, value) for rid, ref, value in corpus}
            ids = case["retrieved_ids"]
            original, _ = pack([(rid, by_id[rid][1]) for rid in ids])
            if (original != case["retrieved"] or [by_id[rid][0] for rid in ids] != case["retrieved_refs"]):
                raise ValueError(f"original records differ for {qid}")
            if dataset == "locomo":
                sessions = [ref.split(":")[0] for _, ref, _ in corpus]
            else:
                sessions = positions[qid]
            def count(records):
                return prompt_tokens(tokenizer, case["question"], case["question_date"], records)
            selected, budget, used, added = choose(case["question"], ids, corpus, sessions, count)
            old = json.loads((baseline / f"{i:04d}-retrieved.json").read_text())
            if (old["tokens_in"] != budget or old["context_sha256"] != fingerprint(packet(case, "retrieved"))
                    or old["identity"] != {"dataset": dataset, "qid": qid, "arm": "retrieved"}):
                raise ValueError(f"tokenizer, baseline receipt or context drift for {qid}")
            records, _ = pack([(rid, by_id[rid][1]) for rid in selected])
            cases.append({**case, "retrieved": records, "retrieved_ids": selected,
                          "retrieved_refs": [by_id[rid][0] for rid in selected]})
            audit.append(dict(dataset=dataset, qid=qid, baseline_tokens=budget, candidate_tokens=used,
                              baseline_ids=ids, candidate_ids=selected, added=added,
                              selection_ms=round((perf_counter()-start)*1000, 2)))
    metadata = dict(baseline_cases_sha256=baseline_hash, cases_sha256=fingerprint(cases), fixture_sha256=fixture_hash,
                    tokenizer_sha256=public.digest_file(tokenizer_path), selector_sha256=public.digest_file(Path(__file__)),
                    rows=audit)
    output.mkdir(parents=True, exist_ok=False)
    (output / "cases.json").write_text(serialized(cases))
    (output / "selection.json").write_text(serialized(metadata))
    print(f"{len(audit)} verified budgets, {sum(bool(r['added']) for r in audit)} packets changed")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for label in ("baseline", "fixture", "cache", "report", "tokenizer", "output"):
        parser.add_argument("--"+label, required=True, type=Path)
    args = parser.parse_args()
    prepare(args.baseline, args.fixture, args.cache, args.report, args.tokenizer, args.output)
