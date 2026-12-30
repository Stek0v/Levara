"""Pack a frozen BM25 pool using visible query coverage and the original request's token budget.

python -m benchmark.public_blind_pack --ranked ranked.json --baseline RUN --fixture fixture.sqlite3 --tokenizer tokenizer.json --output selected.json
"""
import argparse
from collections import Counter
from contextlib import closing
import json
from math import log, fsum
from pathlib import Path
import re
import sqlite3

from .memory_retrieval_public import digest_file
from .public_reader import EVIDENCE_PROMPT, fingerprint, packet
from .public_reader_context import pack
from .public_reader_neighbors import prompt_tokens
from .public_wide_pool import DEPTH, STOP


def terms(text):
    return set(re.findall(r"[^\W_]+", text.casefold())) - STOP


def choose(question, ranked_texts, budget, count):
    """Pick whole records. Rank positions identify candidates only within this function."""
    query = terms(question)
    matched = [terms(text) & query for text in ranked_texts]
    df = Counter(term for words in matched for term in words)
    weight = {term: log(1 + (len(matched) - freq + 0.5) / (freq + 0.5)) for term, freq in df.items()}
    chosen, covered = [], set()
    used = count([])
    if used > budget:
        raise ValueError("empty packet exceeds frozen token budget")
    while len(chosen) < 5:
        def priority(i):
            gain = fsum(weight[t] for t in sorted(matched[i] - covered)) if chosen else 0
            return (-(1 + gain) / (i + 1), i)

        for i in sorted(set(range(len(matched))) - set(chosen), key=priority):
            trial = count([ranked_texts[j] for j in [*chosen, i]])
            if trial <= budget:
                chosen.append(i)
                covered.update(matched[i])
                used = trial
                break
        else:
            break
    return chosen, used


def run(ranked, baseline, fixture, tokenizer, output):
    from tokenizers import Tokenizer

    manifest = json.loads((baseline / "manifest.json").read_bytes())
    pool = json.loads(ranked.read_bytes())
    cases = baseline / "cases.json"
    if (digest_file(cases) != manifest["cases_sha256"] or pool["cases_sha256"] != manifest["cases_sha256"]
            or pool["capture_sha256"] != manifest["capture_sha256"] or digest_file(fixture) != pool["fixture_sha256"]
            or pool["fts_max_depth"] != DEPTH or manifest["prompt_sha256"] != fingerprint(EVIDENCE_PROMPT)
            or manifest["model"] != "qwen2.5:1.5b"):
        raise ValueError("frozen reader cohort, pool, prompt or model mismatch")
    encoder = Tokenizer.from_file(str(tokenizer))
    rows = []
    seen = set()
    with closing(sqlite3.connect(fixture.resolve().as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        # cases.json is an old mixed artifact. Project only these four visible columns at input.
        questions = db.execute("""SELECT value->>'dataset', value->>'qid', value->>'question', value->>'question_date'
                                  FROM json_each(?) ORDER BY key""", (cases.read_text(),)).fetchall()
        if len(questions) != manifest["questions"]:
            raise ValueError("cohort size mismatch")
        for i, ((dataset, qid, question, date), ranking) in enumerate(zip(questions, pool["rows"], strict=True)):
            key = dataset, qid
            if key in seen or key != (ranking["dataset"], ranking["qid"]):
                raise ValueError("duplicate or misaligned request")
            seen.add(key)
            scope = db.execute("SELECT collection,question FROM questions WHERE dataset=? AND qid=?", key).fetchone()
            if not scope or scope[1] != question:
                raise ValueError("question differs from frozen fixture")
            ids, baseline_ids = ranking["fts_ids"], ranking["sql_ids"][:5]
            if len(ids) > DEPTH or len(ids) != len(set(ids)) or len(baseline_ids) != len(set(baseline_ids)):
                raise ValueError("duplicate or oversized ranking")
            needed = set(ids) | set(baseline_ids)
            records = dict(db.execute("""SELECT id,value FROM corpus WHERE collection=?
                                         AND id IN (SELECT value FROM json_each(?))""",
                                      (scope[0], json.dumps(sorted(needed)))))
            if records.keys() != needed:
                raise ValueError("record outside request scope")

            def visible(texts):
                return pack(enumerate(texts))[0]

            def count(texts):
                return prompt_tokens(encoder, question, date, visible(texts))

            original = [records[rid] for rid in baseline_ids]
            receipt = json.loads((baseline / f"{i:04d}-retrieved.json").read_bytes())
            budget = receipt["tokens_in"]
            body = packet({"question": question, "question_date": date, "retrieved": visible(original)}, "retrieved")
            if (receipt["identity"] != {"dataset": dataset, "qid": qid, "arm": "retrieved"}
                    or fingerprint(body) != receipt["context_sha256"] or count(original) != budget):
                raise ValueError("original physical records, reader receipt or budget mismatch")
            positions, used = choose(question, [records[rid] for rid in ids], budget, count)
            rows.append(dict(dataset=dataset, qid=qid, selected_ids=[ids[j] for j in positions],
                             baseline_tokens=budget, candidate_tokens=used))
    result = dict(ranked_sha256=digest_file(ranked), fixture_sha256=pool["fixture_sha256"],
                  tokenizer_sha256=digest_file(tokenizer), selector_sha256=digest_file(Path(__file__)),
                  cases_sha256=manifest["cases_sha256"], rows=rows)
    output.parent.mkdir(parents=True, exist_ok=True)
    with output.open("x") as f:
        json.dump(result, f, indent=2)
        f.write("\n")
    print(f"{len(rows)} verified requests written to {output}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("ranked", "baseline", "fixture", "tokenizer", "output"):
        parser.add_argument("--" + name, required=True, type=Path)
    run(**vars(parser.parse_args()))
