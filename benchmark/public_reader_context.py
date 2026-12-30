"""Build paired reader inputs from a complete public MCP capture and its pinned sources.

Only question, question_date, and the chosen list of {key, value} records are model inputs.
Sampling uses question IDs, conversation/type and a seed, independently of ranking and answers.
"""
from collections import defaultdict
from contextlib import closing
import hashlib
import json
from pathlib import Path
import sqlite3

if __package__:
    from . import memory_retrieval_public as public
else:
    import memory_retrieval_public as public


def question_group(dataset, qid, category):
    if dataset == "locomo":
        return {"1": "multihop", "2": "temporal", "5": "abstention"}.get(category)
    if qid.endswith("_abs"):
        return "abstention"
    return {"multi-session": "multihop", "temporal-reasoning": "temporal"}.get(category)


def select(questions, per_group, seed):
    if per_group < 0:
        raise ValueError("per_group must be nonnegative")

    def rank(value):
        return hashlib.sha256(json.dumps([seed, value], ensure_ascii=False).encode()).digest()

    strata = defaultdict(lambda: defaultdict(list))
    for (dataset, qid), (_, category, _, _) in questions.items():
        group = question_group(dataset, qid, category)
        if group:
            bucket = qid.split("/")[0] if dataset == "locomo" else category
            strata[dataset, group][bucket].append((dataset, qid))
    selected = set()
    for buckets in strata.values():
        # Balance conversation IDs (LoCoMo) and question types (LongMemEval refusals).
        ordered = [sorted(buckets[b], key=rank) for b in sorted(buckets, key=rank)]
        population = [bucket[i] for i in range(max(map(len, ordered))) for bucket in ordered if i < len(bucket)]
        selected.update(population[:per_group] if per_group else population)
    return selected


def pack(pairs):
    """Use neutral aliases in the visible packet, keep canonical provenance in an aligned sidecar."""
    return ([{"key": f"R{i}", "value": value} for i, (_, value) in enumerate(pairs, 1)],
            [identity for identity, _ in pairs])


def longmem_oracle(case, abstention):
    required = set(case["answer_session_ids"])
    found = set()
    pairs, flags = [], []
    for i, (sid, date, turns) in enumerate(zip(case["haystack_session_ids"], case["haystack_dates"],
                                              case["haystack_sessions"], strict=True)):
        if sid not in required:
            continue
        found.add(sid)
        marked = [(j, t) for j, t in enumerate(turns) if t.get("has_answer") is True]
        if abstention or not marked:
            if not abstention:
                flags.append(f"unmarked_session:{sid}")
            value = "\n".join(f"{t['role']}: {t['content']}" for t in turns)
            pairs.append((f"{i}/{sid}", date + "\n" + value))
        else:
            for j, turn in marked:
                pairs.append((f"{i}/{sid}/{j}", f"{date}\n{turn['role']}: {turn['content']}"))
    flags.extend(f"missing_session:{sid}" for sid in sorted(required - found))
    return pairs, flags


def capture(db, path, report):
    manifest = json.loads(db.execute("SELECT body FROM manifest").fetchone()[0])
    pinned_sources = {k: list(v) for k, v in public.SOURCES.items()}
    if (manifest["protocol"] != public.PROTOCOL or manifest["sources"] != pinned_sources
            or report["fixture"] != {**manifest, "fixture_sha256": public.digest_file(path)}):
        raise ValueError("public fixture, source or capture fingerprint mismatch")
    questions = {(d, q): (coll, cat, question, json.loads(gold)) for d, q, coll, cat, question, gold
                 in db.execute("SELECT dataset,qid,collection,category,question,gold FROM questions")}
    if len(questions) != 2486 or set(report["metrics"]) != set(public.SOURCES):
        raise ValueError("expected the complete pinned LoCoMo10 and LongMemEval-S population")
    identities = {i: (coll, ref) for i, coll, ref in db.execute("SELECT id,collection,evidence FROM records")}
    ranked = {}
    for row in report["rows"]:
        key = (row["dataset"], row["qid"])
        if key not in questions or key in ranked or row["error"] is not None:
            raise ValueError(f"unexpected, duplicate or failed query {key}")
        coll, cat, _, gold = questions[key]
        ids = row["raw_result_ids"]
        if cat != row["category"] or gold != row["gold"] or len(ids) != len(set(ids)):
            raise ValueError(f"changed category, annotation or duplicate returned record for {key}")
        if any(rid not in identities or identities[rid][0] != coll for rid in ids):
            raise ValueError(f"unscoped record for {key}")
        if list(dict.fromkeys(identities[rid][1] for rid in ids))[:5] != row["top5"]:
            raise ValueError(f"stored retrieval order differs for {key}")
        ranked[key] = ids[:5]
    if questions.keys() != ranked.keys():
        raise ValueError("incomplete capture")
    return questions, ranked


def prepare(cache: Path, fixture: Path, report: Path, per_group: int, seed: str):
    """Yield all six requested strata. A zero per-group limit selects their entire population."""
    path = (fixture / "fixture.sqlite3").resolve(strict=True)
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        questions, ranked = capture(db, path, json.loads(report.read_text()))
        selected = select(questions, per_group, seed)
        sources = {name: public.cached_source(cache, name) for name in public.SOURCES}
        for dataset, source in sources.items():
            for history in public.json_items(source):
                if dataset == "locomo":
                    rows = [(f"{history['sample_id']}/{i}", qa) for i, qa in enumerate(history["qa"])]
                else:
                    rows = [(history["question_id"], history)]
                for qid, qa in rows:
                    key = dataset, qid
                    if key not in selected:
                        continue
                    selected.remove(key)
                    coll, category, question, gold = questions[key]
                    group = question_group(dataset, qid, category)
                    abstain = group == "abstention"
                    if dataset == "locomo":
                        labels = set(public.locomo_gold(qa["evidence"]))
                        # Fixed-width record keys are in original dialogue order.
                        oracle = [(ref, value) for ref, value in db.execute(
                            "SELECT evidence,value FROM corpus WHERE collection=? ORDER BY key", (coll,))
                                  if ref in labels]
                        flags = ["missing_turn:" + ref for ref in sorted(labels - {ref for ref, _ in oracle})]
                    else:
                        labels = set(qa["answer_session_ids"])
                        oracle, flags = longmem_oracle(qa, abstain)
                    if set(gold) != labels or question != qa["question"]:
                        raise ValueError(f"source question or labels differ for {key}")
                    ids = ranked[key]
                    retrieved = []
                    retrieved_refs = []
                    for rid in ids:
                        ref, value = db.execute("SELECT evidence,value FROM corpus WHERE id=?", (rid,)).fetchone()
                        retrieved.append((rid, value))
                        retrieved_refs.append(ref)
                    oracle_packet, oracle_ids = pack(oracle)
                    retrieved_packet, retrieved_ids = pack(retrieved)
                    yield {"dataset": dataset, "qid": qid, "group": group, "question": question,
                           "question_date": qa.get("question_date", ""),
                           "answers": [] if abstain else [str(qa["answer"])],
                           "oracle": oracle_packet, "retrieved": retrieved_packet,
                           "oracle_ids": oracle_ids, "retrieved_ids": retrieved_ids, "oracle_flags": flags,
                           "retrieved_refs": retrieved_refs, "gold_refs": sorted(labels)}
        if selected:
            raise ValueError(f"selected questions missing from sources: {len(selected)}")
