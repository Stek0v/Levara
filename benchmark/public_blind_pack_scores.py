"""Score a frozen public selector against physical gold records after checking every input budget.

python -m benchmark.public_blind_pack_scores --selection selected.json --audit audit.json --ranks ranked.json \
    --baseline RUN --fixture fixture.sqlite3 --tokenizer tokenizer.json --output scored.json
"""
import argparse
from collections import defaultdict
from contextlib import closing
import json
from pathlib import Path
import sqlite3

from .memory_retrieval_public import digest_file
from .public_pool_coverage import check_ids
from .public_reader import fingerprint, packet
from .public_reader_context import pack
from .public_reader_neighbors import prompt_tokens


def indexed(rows):
    by_key = {(r["dataset"], r["qid"]): r for r in rows}
    if len(by_key) != len(rows):
        raise ValueError("duplicate question identity")
    return by_key


def budgeted_prefixes(ranked, cap, count):
    """Both rank-only controls skip whole records that would exceed the per-query cap."""
    results = {}
    kept = []
    for depth in (5, 40):
        start = 0 if depth == 5 else 5
        for rid in ranked[start:depth]:
            if len(kept) == 5:
                break
            if count(kept + [rid]) <= cap:
                kept.append(rid)
        results[f"bm25_{depth}"] = list(kept)
    return results


def score(selection, audit, ranks, baseline, fixture, tokenizer):
    from tokenizers import Tokenizer

    selected, gold, ranked = (json.loads(p.read_bytes()) for p in (selection, audit, ranks))
    cases = json.loads((baseline / "cases.json").read_bytes())
    manifest = json.loads((baseline / "manifest.json").read_bytes())
    hashes = {"ranked_sha256": digest_file(ranks), "fixture_sha256": digest_file(fixture),
              "tokenizer_sha256": digest_file(tokenizer)}
    if any(selected[k] != v or gold[k] != v for k, v in hashes.items()):
        raise ValueError("selection or gold run used different ranks, fixture or tokenizer")
    cases_sha = fingerprint(cases)
    if (any(source["cases_sha256"] != cases_sha for source in (selected, gold, ranked, manifest))
            or ranked["capture_sha256"] != manifest["capture_sha256"]
            or ranked["fixture_sha256"] != hashes["fixture_sha256"]):
        raise ValueError("baseline capture or cohort drift")
    candidate, annotations, pool = (indexed(src["rows"]) for src in (selected, gold, ranked))
    cohort = indexed(cases)
    if not (cohort.keys() == candidate.keys() == annotations.keys() == pool.keys()):
        raise ValueError("selection, audit, ranks and original question identities differ")
    encoder = Tokenizer.from_file(str(tokenizer))
    rows = []
    with closing(sqlite3.connect(fixture.resolve().as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
        for i, (key, case) in enumerate(cohort.items()):
            record = json.loads((baseline / f"{i:04d}-retrieved.json").read_bytes())
            scoped, question = db.execute("SELECT collection,question FROM questions WHERE dataset=? AND qid=?", key).fetchone()
            fts, sql = pool[key]["fts_ids"], pool[key]["sql_ids"][:5]
            values = dict(db.execute("SELECT id,value FROM corpus WHERE collection=?", (scoped,)))
            check_ids(fts, values.keys(), 40)
            check_ids(sql, values.keys(), 5)
            ids = candidate[key]["selected_ids"]
            check_ids(ids, set(fts), 5)

            def visible(ids):
                return pack([(rid, values[rid]) for rid in ids])[0]

            def count(ids):
                return prompt_tokens(encoder, question, case["question_date"], visible(ids))

            cap = record["tokens_in"]
            used = count(ids)
            if (question != case["question"] or sql != case["retrieved_ids"] or visible(sql) != case["retrieved"]
                    or record["identity"] != {"dataset": key[0], "qid": key[1], "arm": "retrieved"}
                    or record["context_sha256"] != fingerprint(packet(case, "retrieved"))
                    or count(sql) != cap or cap != annotations[key]["token_cap"]
                    or cap != candidate[key]["baseline_tokens"] or used != candidate[key]["candidate_tokens"]
                    or used > cap):
                raise ValueError(f"baseline identity, content or prompt budget mismatch for {key}")
            controls = budgeted_prefixes(fts, cap, count)
            gold_ids = annotations[key]["required_physical_ids"]
            arms = {"sql_5": sql, **controls, "candidate": ids}
            full = {arm: set(gold_ids) <= set(picked) for arm, picked in arms.items()} if gold_ids else {}
            is_eligible = bool(gold_ids and annotations[key]["metrics"]["fts40"]["rank_order_witness_fit"])
            if full.get("candidate") and not is_eligible:
                raise ValueError(f"feasible packet contradicts archived ceiling for {key}")
            rows.append(dict(dataset=key[0], qid=key[1], group=case["group"], cap=cap, used=used, eligible=is_eligible,
                             slots=len(ids), full=full, control_ids=controls))

    groups = defaultdict(list)
    for row in rows:
        if row["full"]:
            groups[row["dataset"] + "/" + row["group"]].append(row)
            groups["all"].append(row)
    summary = {}
    for group, population in groups.items():
        eligible = [r for r in population if r["eligible"]]
        metrics = {arm: sum(r["full"][arm] for r in population) for arm in population[0]["full"]}
        paired = {arm: {"gained": sum(r["full"]["candidate"] and not r["full"][arm] for r in population),
                        "lost": sum(not r["full"]["candidate"] and r["full"][arm] for r in population)}
                  for arm in metrics if arm != "candidate"}
        summary[group] = dict(labelled=len(population), ceiling=len(eligible), full=metrics, paired=paired)
    return {**hashes, "selection_sha256": digest_file(selection), "selector_sha256": selected["selector_sha256"],
            "gold_sha256": digest_file(audit),
            "cases_sha256": cases_sha, "auditor_sha256": digest_file(Path(__file__)), "checked": len(rows),
            "summary": summary, "rows": rows}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("selection", "audit", "ranks", "baseline", "fixture", "tokenizer", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()
    result = score(args.selection, args.audit, args.ranks, args.baseline, args.fixture, args.tokenizer)
    with args.output.open("x") as out:
        json.dump(result, out, indent=2)
        out.write("\n")
    print(json.dumps(result["summary"], indent=2))
