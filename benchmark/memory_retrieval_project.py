#!/usr/bin/env python3
"""Measure public recall_memory on frozen project documentation or factual agent memories.

The 20 source documents are read from their tracked Git blobs at FROZEN_REVISION.
Run once per binary and profile with the same fixture and frozen corpus, e.g.
python3 benchmark/memory_retrieval_project.py --cohort project --mode indexed \
    --url http://127.0.0.1:18142 --allow-isolated-writes --competing-owner --output-dir /tmp/before-project
--competing-owner additionally replays all questions after a second authenticated
agent stores its own copy of the corpus in the same vector collection.
Use the factual_quality.py harness for the indexed factual cohort and lifecycle probes.
"""
import argparse
import asyncio
from collections import defaultdict
import json
from pathlib import Path
import secrets
import subprocess
import uuid

if __package__:
    from . import factual_quality as factual, retrieval_quality as document
else:
    import factual_quality as factual
    import retrieval_quality as document


PROJECT = Path(__file__).with_name("retrieval_quality_holdout_cases.json")
CHALLENGE = Path(__file__).with_name("factual_challenge_cases.json")


FROZEN_REVISION = "7666a9a8bd6dca829578c5428173aed83b0543dd"


def project_fixture(snapshot):
    source = json.loads(PROJECT.read_bytes())
    documents = {
        path: subprocess.check_output(["git", "cat-file", "blob", f"{FROZEN_REVISION}:{path}"], cwd=document.ROOT)
        for path in source["documents"]
    }
    if snapshot:
        snapshot_corpus = document.load_corpus(source["documents"], snapshot)
        if snapshot_corpus != documents:
            raise ValueError(f"Snapshot does not match frozen project revision {FROZEN_REVISION}")
    facts, keys_by_source = [], defaultdict(list)
    for path, data in documents.items():
        words = data.decode().split()
        for start in range(0, len(words), 120):
            key = f"{path}#{start}"
            value = " ".join(words[start:start + 170])
            facts.append({"key": key, "value": value, "room": Path(path).stem, "hall": "fact"})
            keys_by_source[path].append((key, value))
            if start + 170 >= len(words):
                break
    cases = []
    for case in source["cases"]:
        path = source["documents"][case["doc"]]
        keys = [key for key, value in keys_by_source[path] if document.supports(value, case["answer_all"])]
        if not keys:
            raise ValueError(f"{case['id']}: gold missing from frozen source windows")
        cases.append({"id": case["id"], "query": case["query"], "category": case["kind"],
                      "answer_mode": "answer", "expected_keys": keys, "accepted_source": path,
                      "answer_all": case["answer_all"]})
    return facts, cases, {path: document.digest(data) for path, data in documents.items()}


async def connect(url):
    client = factual.client_class()(url)
    try:
        token = await client.login_or_register(f"{uuid.uuid4().hex}@quality.invalid", secrets.token_urlsafe(32))
        client.test_owner = factual.owner_from_token(token)
        await client.connect()
        return client
    except BaseException:
        await client.close()
        raise


async def seed(client, facts, collection, mode):
    # The outbox status endpoint returns at most 100 jobs. Verify bounded batches.
    for start in range(0, len(facts), 24):
        batch = facts[start:start + 24]
        if mode == "indexed":
            await factual.seed(client, batch, collection, 240)
        else:
            for fact in batch:
                saved, _, _ = await client.call("save_memory", collection=collection, **fact)
                if saved.get("ok") is not True or saved.get("index_job_id"):
                    raise factual.InfrastructureError("Expected acknowledged SQL-only save")
    gold = {}
    for room in sorted({f["room"] for f in facts}):
        rows, _, _ = await client.call("list_memories", collection=collection, room=room)
        by_key = {row["key"]: row for row in rows["memories"]}
        for fact in (f for f in facts if f["room"] == room):
            row = by_key.get(fact["key"])
            if not row or not row.get("id") or row["owner_id"] != client.test_owner or any(
                    row.get(field) != value for field, value in fact.items()):
                raise factual.InfrastructureError(f"Canonical memory differs for {fact['key']}")
            gold[fact["key"]] = {**fact, "id": row["id"], "owner_id": client.test_owner, "collection": collection}
    return gold


async def verify_index(client, collection, mode, count):
    stats, _, _ = await client.call("runtime_stats")
    sidecars = [c for c in (stats.get("collections") or []) if c["name"] == "_memories_" + collection]
    if mode == "indexed":
        if len(sidecars) != 1 or sidecars[0].get("records") != count:
            raise factual.InfrastructureError(f"Expected {count} vectors, got {sidecars}")
        if sidecars[0].get("dim", 0) <= 0 or not sidecars[0].get("embedding_model"):
            raise factual.InfrastructureError("Missing indexed model or dimensions")
    elif sidecars:
        raise factual.InfrastructureError("Unexpected vector collection in SQL-only profile")
    return sidecars


async def evaluate(client, collection, cases, gold, is_project, metadata, output):
    output.mkdir()
    rows = []
    for case in cases:
        row = {"case_id": case["id"], "category": case["category"], "query": case["query"],
               "expected_keys": case["expected_keys"]}
        if is_project:
            row.update(accepted_source=case["accepted_source"], answer_all=case["answer_all"])
        try:
            filters = {field: case[field] for field in ("room", "hall") if field in case}
            payload, _, latency = await client.call("recall_memory", collection=collection, query=case["query"], **filters)
            results = factual.recall_rows(payload)
            metric = factual.score_case(case, results, gold, collection, client.test_owner)
            # Overlapping windows are alternate evidence for the same answer.
            # Factual cases instead require every distinct gold fact.
            recall = float(metric["mrr"] >= 1 / 5) if is_project else metric["recall"]["5"]
            row.update(status="pass" if not metric["violations"] and recall in (1, None) else "fail",
                       results=results, recall_at_5=recall, violations=metric["violations"], latency_ms=latency)
        except Exception as error:
            row.update(status="error", error=str(error), results=[], recall_at_5=0 if case["expected_keys"] else None)
        rows.append(row)
    report = {**metadata, "collection": collection, "owner_id": client.test_owner, "cases": rows}
    factual.write_json(output / "queries.json", report)
    factual.write_json(output / "gold.json", gold)
    positives = [r["recall_at_5"] for r in rows if r["recall_at_5"] is not None]
    summary = {"planned": len(cases), "positive": len(positives), "macro_recall_at_5": sum(positives) / len(positives),
               "errors": sum(r["status"] == "error" for r in rows), "violations": sum(len(r.get("violations", [])) for r in rows)}
    factual.write_json(output / "summary.json", summary)
    print(output.name, json.dumps(summary), flush=True)
    if summary["errors"] or summary["violations"]:
        raise RuntimeError("Infrastructure error or canonical identity/integrity violation; inspect queries.json")


async def run_challenge(args):
    corpus = factual.load_fixture(CHALLENGE)
    projects = [p["id"] for p in corpus["projects"]]
    fields = ("key", "value", "room", "hall")
    root = args.output_dir
    root.mkdir(parents=True, exist_ok=False)
    client = await connect(args.url)
    try:
        batches = []
        prefix = "challenge_" + uuid.uuid4().hex[:12]
        for project in projects:
            collection = prefix + "_" + project
            output = root / project
            output.mkdir()
            facts = [{k: f[k] for k in fields} for f in corpus["facts"] if f["project"] == project]
            cases = [c for c in corpus["cases"] if c["project"] == project]
            fixture = output / "fixture.json"
            factual.write_json(fixture, {"schema_version": 1, "project": project, "facts": facts, "cases": cases})
            gold = await seed(client, facts, collection, args.mode)
            metadata = {"fixture_sha256": document.digest(fixture.read_bytes()),
                        "challenge_sha256": document.digest(CHALLENGE.read_bytes()),
                        "mode": args.mode, "cohort": "challenge", "project": project,
                        "embedding": await verify_index(client, collection, args.mode, len(facts))}
            batches.append((collection, cases, gold, metadata, output))
        # All projects exist under the same caller before any of the questions run.
        for collection, cases, gold, metadata, output in batches:
            await evaluate(client, collection, cases, gold, False, metadata, output / "ordinary")
    finally:
        await client.close()


async def run(args):
    if args.cohort == "challenge":
        if args.competing_owner or args.snapshot_run:
            raise ValueError("challenge uses one caller across isolated project collections")
        return await run_challenge(args)
    project = args.cohort == "project"
    path = PROJECT if project else factual.FIXTURE
    if project:
        facts, cases, hashes = project_fixture(args.snapshot_run)
    else:
        fixture = factual.load_fixture()
        facts, cases, hashes = fixture["facts"], fixture["cases"], {}
    args.output_dir.mkdir(parents=True, exist_ok=False)
    metadata = {"fixture_sha256": document.digest(path.read_bytes()), "corpus_sha256": hashes,
                "harness_sha256": document.digest(Path(__file__).read_bytes()),
                "mode": args.mode, "cohort": args.cohort, "seed_count_per_owner": len(facts),
                "project_revision": FROZEN_REVISION if project else None}
    collection = "quality_" + uuid.uuid4().hex[:12]
    clients = []
    try:
        primary = await connect(args.url)
        clients.append(primary)
        gold = await seed(primary, facts, collection, args.mode)
        metadata["embedding"] = await verify_index(primary, collection, args.mode, len(facts))
        await evaluate(primary, collection, cases, gold, project, metadata, args.output_dir / "ordinary")
        if args.competing_owner:
            competitor = await connect(args.url)
            clients.append(competitor)
            if primary.test_owner == competitor.test_owner:
                raise factual.InfrastructureError("Separate authenticated owners required")
            other = await seed(competitor, facts, collection, args.mode)
            if {r["id"] for r in gold.values()} & {r["id"] for r in other.values()}:
                raise factual.InfrastructureError("Competitor must have distinct canonical IDs")
            metadata["embedding"] = await verify_index(primary, collection, args.mode, 2 * len(facts))
            await evaluate(primary, collection, cases, gold, project, metadata, args.output_dir / "competing")
    finally:
        await asyncio.gather(*(client.close() for client in clients))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cohort", choices=("project", "factual", "challenge"), required=True)
    parser.add_argument("--mode", choices=("sql", "indexed"), required=True)
    parser.add_argument("--allow-isolated-writes", action="store_true", required=True)
    parser.add_argument("--url", required=True)
    parser.add_argument("--snapshot-run", type=Path, help="Hash-verified snapshot from retrieval_quality.py")
    parser.add_argument("--competing-owner", action="store_true")
    parser.add_argument("--output-dir", type=Path, required=True)
    args = parser.parse_args()
    args.url = factual.validate_url(args.url)
    asyncio.run(run(args))


if __name__ == "__main__":
    main()
