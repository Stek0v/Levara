#!/usr/bin/env python3
"""Compare indexed recall at four synthetic owner densities, optionally using one frozen HNSW graph."""
import argparse
import asyncio
from contextlib import contextmanager, ExitStack
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import math
import os
from pathlib import Path
import random
import secrets
import shutil
import signal
import socket
import sqlite3
import statistics
import subprocess
import time
import threading

import requests

import factual_quality as fq


DENSITIES = (1, 4, 12, 24)
SEED = 27419
PORTS = (18153, 18154)
MODEL = "embeddinggemma-300m"
ENDPOINT = "http://127.0.0.1:9101/v1/embeddings"


def checksum(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        while chunk := stream.read(1024 * 1024):
            digest.update(chunk)
    return digest.hexdigest()


@contextmanager
def seed_embeddings():
    # Reuse the sidecar's unmodified response only for an identical POST body.
    # This cache exists during fixture ingestion. Timed queries go to the sidecar.
    cache = {}
    counts = {"unique_requests": 0, "cache_hits": 0}

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            if self.path != "/v1/embeddings":
                self.send_error(404)
                return
            body = self.rfile.read(int(self.headers["Content-Length"]))
            if body in cache:
                counts["cache_hits"] += 1
            else:
                try:
                    upstream = requests.post(ENDPOINT, data=body, headers={"Content-Type": "application/json"}, timeout=30)
                    upstream.raise_for_status()
                except requests.RequestException as error:
                    self.send_error(502, str(error))
                    return
                cache[body] = upstream.content
                counts["unique_requests"] += 1
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(cache[body])

        def log_message(self, fmt, *args):
            pass

    with HTTPServer(("127.0.0.1", PORTS[1]), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{PORTS[1]}/v1/embeddings", counts
        finally:
            server.shutdown()
            thread.join()


@contextmanager
def serve(binary, directory, port, signing_key, phase, endpoint=ENDPOINT, *, snapshots=False,
          embed_model=MODEL, service_env=None):
    with socket.socket() as check:
        if check.connect_ex(("127.0.0.1", port)) == 0:
            raise RuntimeError(f"benchmark port {port} already has a listener")
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR") if k in os.environ}
    env.update(DB_PROVIDER="sqlite", DB_PATH=str(directory / "levara.db"),
               LEVARA_MCP_TOOLSET="full", JWT_SECRET=signing_key,
               RATE_LIMIT_AUTH_MAX="10000", RATE_LIMIT_USER_MAX="10000")
    env.update(service_env or {})
    command = [str(binary), "-profile=standalone-embed", "-host=127.0.0.1", f"-port={port}",
               "-grpc-port=0", "-data-dir=" + str(directory / "vectors"), "-dim=768",
               "-embed-endpoint=" + endpoint, "-embed-model=" + embed_model, "-embed-require=true",
               "-embed-keepalive-interval=0", "-require-auth=true",
               "-mcp-audit-log=" + str(directory / "audit")]
    if snapshots:
        command.append("-hnsw-snapshots=true")
    url = f"http://127.0.0.1:{port}"
    with (directory / (phase + ".log")).open("w") as log:
        process = subprocess.Popen(command, env=env, cwd=directory, stdout=log, stderr=subprocess.STDOUT)
        try:
            for _ in range(120):
                if process.poll() is not None:
                    raise RuntimeError(f"{phase} startup failed, see {log.name}")
                try:
                    if requests.get(url + "/health", timeout=1).ok:
                        break
                except requests.RequestException:
                    pass
                time.sleep(0.25)
            else:
                raise RuntimeError(f"{phase} health timeout")
            yield url
        finally:
            if process.poll() is None:
                process.send_signal(signal.SIGTERM)
                process.wait(timeout=90)


def collection(n):
    return f"owner_density_{n}"


def graph_fingerprints(directory, notes_per_owner):
    """Check every density graph covers its entire stopped WAL; identify exact file replacement."""
    vectors = directory / "vectors"
    expected = {"_memories_" + collection(n): n * notes_per_owner for n in DENSITIES}
    snapshots = sorted(vectors.glob("*/collections/*/hnsw.snapshot"))
    if sorted(path.parent.name for path in snapshots) != sorted(expected):
        raise RuntimeError(f"{directory}: missing, extra, or duplicate density snapshots: {snapshots}")
    fingerprints = {}
    for path in snapshots:
        name = path.parent.name
        wal = path.with_name("meta.bin.wal")
        if path.is_symlink() or not path.is_file() or wal.is_symlink() or not wal.is_file():
            raise RuntimeError(f"{name}: expected regular graph and WAL files")
        graph = json.loads(path.read_bytes())
        wal_size = wal.stat().st_size
        wal_hash = checksum(wal)
        if (graph.get("magic"), graph.get("version"), graph.get("dimension")) != ("levara-hnsw", 1, 768):
            raise RuntimeError(f"{name}: unexpected HNSW snapshot envelope")
        if not wal_size or (graph.get("wal_prefix_bytes"), graph.get("wal_prefix_sha256")) != (wal_size, wal_hash):
            raise RuntimeError(f"{name}: graph snapshot does not cover the complete WAL")
        nodes = graph["nodes"]
        if len(nodes) != expected[name] or any(node.get("deleted") for node in nodes):
            raise RuntimeError(f"{name}: expected {expected[name]} active nodes, got {len(nodes)} nodes")
        stat = path.stat()
        fingerprints[name] = {"path": str(path.relative_to(directory)), "snapshot_sha256": checksum(path),
                              "inode": stat.st_ino, "mtime_ns": stat.st_mtime_ns, "nodes": len(nodes),
                              "wal_bytes": wal_size, "wal_sha256": wal_hash}
    return fingerprints


def check_snapshot_log(directory, phase):
    log = directory / (phase + ".log")
    messages = log.read_text(errors="replace")
    for line in messages.splitlines():
        if "WARNING: failed to publish HNSW snapshot" in line or "WARNING: failed to load collection" in line:
            raise RuntimeError(f"{log}: {line}")
    for n in DENSITIES:
        if f'Loaded collection "_memories_{collection(n)}"' not in messages:
            raise RuntimeError(f"{log}: missing successful density {n} collection load")


async def seed_snapshot(url, root, fixture):
    client_type = fq.client_class()
    clients, tokens, gold = [], [], {}
    try:
        for i in range(max(DENSITIES)):
            client = client_type(url)
            clients.append(client)
            token = await client.login_or_register(f"owner-{i}@density.invalid", secrets.token_urlsafe(32))
            tokens.append(token)
            await client.connect()
        if len(set(map(fq.owner_from_token, tokens))) != len(clients):
            raise RuntimeError("owner IDs are not unique")
        for n in DENSITIES:
            # Shuffle write order across facts AND owners, independent of questions and judgments.
            rows = [(i, f) for i in range(n) for f in fixture["facts"]]
            random.Random(SEED + n).shuffle(rows)
            for i, fact in rows:
                payload, _, _ = await clients[i].call("save_memory", collection=collection(n), **fact)
                if payload.get("ok") is not True or not payload.get("index_job_id"):
                    raise RuntimeError("save_memory returned no durable index job")
            for i in range(n):
                gold[n, i] = await fq.read_gold(clients[i], fixture["facts"], collection(n), fq.owner_from_token(tokens[i]))
            print(f"seeded density {n} ({len(rows)} notes)", flush=True)
        deadline = time.monotonic() + 1200
        with sqlite3.connect(f"file:{root / 'levara.db'}?mode=ro", uri=True) as db:
            while time.monotonic() < deadline:
                counts = dict(db.execute("SELECT status, COUNT(*) FROM memory_index_jobs GROUP BY status"))
                if counts == {"completed": sum(DENSITIES) * len(fixture["facts"])}:
                    break
                if counts.get("dead_letter"):
                    raise RuntimeError(f"index failures {counts}")
                await asyncio.sleep(1)
            else:
                raise RuntimeError(f"index timeout {counts}")
        await check_index(clients[0], fixture)
        return tokens, gold
    finally:
        for client in clients:
            await client.close()


async def check_index(client, fixture):
    stats, _, _ = await client.call("runtime_stats")
    groups = {c["name"]: c for c in stats.get("collections", [])}
    for n in DENSITIES:
        row = groups.get("_memories_" + collection(n), {})
        if (row.get("records"), row.get("dim"), row.get("embedding_model")) != (n * len(fixture["facts"]), 768, MODEL):
            raise RuntimeError(f"density {n}: index not ready: {row}")


def schedule(cases):
    # Randomly rotate authenticated owners through questions; IDs, insert ranks and
    # expected keys never enter this assignment. Every owner is queried before reuse.
    for n in DENSITIES:
        rng = random.Random(SEED + n + 100)
        owners = []
        while len(owners) < len(cases):
            group = list(range(n))
            rng.shuffle(group)
            owners.extend(group)
        yield from ((n, owner, case) for owner, case in zip(owners, cases))


def summary(rows):
    recall = [row["recall_at_5"] for row in rows if row["recall_at_5"] is not None]
    latencies = sorted(row["latency_ms"] for row in rows)
    return {"queries": len(rows), "queries_with_gold": len(recall), "recall_at_5": statistics.mean(recall),
            "unauthorized_rows": sum(row["unauthorized_rows"] for row in rows),
            "integrity_violations": sum(len(row["violations"]) for row in rows),
            "latency_p95_ms": latencies[math.ceil(0.95 * len(latencies)) - 1]}


async def measure(urls, fixture, tokens, gold, output):
    client_type = fq.client_class()
    clients, rows = {name: [] for name in urls}, []
    try:
        for name, url in urls.items():
            for token in tokens:
                client = client_type(url, auth_token=token)
                clients[name].append(client)
                await client.connect()
            await check_index(clients[name][0], fixture)
            await clients[name][0].call("recall_memory", query="warm-up", collection=collection(1))
        with (output / "queries.jsonl").open("w") as stream:
            for index, (n, i, case) in enumerate(schedule(fixture["cases"])):
                order = list(urls) if index % 2 == 0 else list(reversed(urls))
                for name in order:
                    owner = fq.owner_from_token(tokens[i])
                    payload, _, latency = await clients[name][i].call("recall_memory", query=case["query"],
                        collection=collection(n), **{k: case[k] for k in ("room", "hall") if k in case})
                    hits = fq.recall_rows(payload)
                    score = fq.score_case(case, hits, gold[n, i], collection(n), owner)
                    row = {"binary": name, "owners": n, "owner_slot": i, "owner_id": owner, "case": case["id"],
                           "recall_at_5": score["recall"]["5"], "latency_ms": latency,
                           "unauthorized_rows": sum(hit.get("owner_id") != owner for hit in hits),
                           "violations": score["violations"], "ranked_ids": [hit.get("id") for hit in hits]}
                    rows.append(row)
                    stream.write(json.dumps(row) + "\n")
                if (index + 1) % len(fixture["cases"]) == 0:
                    stream.flush()
                    print(f"measured density {n}", flush=True)
        return {name: {"pooled": summary([r for r in rows if r["binary"] == name]),
                       "conditions": {n: summary([r for r in rows if r["binary"] == name and r["owners"] == n])
                                      for n in DENSITIES}} for name in urls}
    finally:
        for group in clients.values():
            for client in group:
                await client.close()


def check_paired_rankings(output, cases):
    pairs = {}
    for line in (output / "queries.jsonl").read_text().splitlines():
        row = json.loads(line)
        key = (row["owners"], row["owner_slot"], row["case"])
        arms = pairs.setdefault(key, {})
        if row["binary"] in arms:
            raise RuntimeError(f"duplicate density ranking for {key}, arm {row['binary']}")
        arms[row["binary"]] = row["ranked_ids"]
    expected = {(n, slot, case["id"]) for n, slot, case in schedule(cases)}
    if pairs.keys() != expected:
        raise RuntimeError(f"incomplete A/A schedule: missing={sorted(expected - pairs.keys())}, extra={sorted(pairs.keys() - expected)}")
    divergent = [{"owners": n, "owner_slot": slot, "case": case}
                 for (n, slot, case), arms in pairs.items()
                 if set(arms) != {"baseline", "candidate"} or arms["baseline"] != arms["candidate"]]
    return {"paired_queries": len(pairs), "divergent": divergent}


async def run(args):
    output = args.output_dir.resolve()
    output.mkdir(parents=True, exist_ok=False)
    fixture = fq.load_fixture()
    binaries = {"baseline": args.baseline.resolve(), "candidate": args.candidate.resolve()}
    roots = {name: output / name for name in binaries}
    for root in roots.values():
        root.mkdir()
    signing_key = secrets.token_hex(32)
    with seed_embeddings() as (endpoint, cache_stats):
        with serve(binaries["baseline"], roots["baseline"], PORTS[0], signing_key, "seed", endpoint) as url:
            tokens, gold = await seed_snapshot(url, roots["baseline"], fixture)
    fq.write_json(output / "gold.json", {f"{n}/{i}": records for (n, i), records in gold.items()})
    src, dst = roots["baseline"], roots["candidate"]
    notes_per_owner = len(fixture["facts"])
    if args.exact_graph:
        # The first opt-in open on stopped, complete WAL files publishes the graph.
        # Enabling snapshots during writes can publish an empty or partial prefix.
        with serve(binaries["baseline"], src, PORTS[0], signing_key, "publish", snapshots=True):
            pass
        check_snapshot_log(src, "publish")
        graph_fingerprints(src, notes_per_owner)
    # Only stopped database/index files are copied. Authentication uses the same
    # ephemeral signing key on both processes. Neither passwords nor tokens are saved.
    for path in src.glob("levara.db*"):
        shutil.copy2(path, dst / path.name)
    shutil.copytree(src / "vectors", dst / "vectors")
    manifest = {}
    for path in [*src.glob("levara.db*"), *(src / "vectors").rglob("*")]:
        if path.is_file():
            rel = path.relative_to(src)
            manifest[str(rel)] = checksum(path)
            if checksum(dst / rel) != manifest[str(rel)]:
                raise RuntimeError(f"snapshot differs for {rel}")
    fq.write_json(output / "snapshot.sha256.json", manifest)
    graphs = {}
    if args.exact_graph:
        graphs = {name: graph_fingerprints(root, notes_per_owner) for name, root in roots.items()}
    with ExitStack() as stack:
        urls = {name: stack.enter_context(serve(binary, roots[name], port, signing_key, "measure", snapshots=args.exact_graph))
                for (name, binary), port in zip(binaries.items(), PORTS)}
        results = await measure(urls, fixture, tokens, gold, output)
    if args.exact_graph:
        for name, root in roots.items():
            check_snapshot_log(root, "measure")
            if graph_fingerprints(root, notes_per_owner) != graphs[name]:
                raise RuntimeError(f"{name}: a frozen snapshot was replaced or its WAL changed")
    for result in results.values():
        result["mean_condition_recall_at_5"] = statistics.mean(c["recall_at_5"] for c in result["conditions"].values())
    report = {"fixture_sha256": checksum(fq.FIXTURE), "binary_sha256": {k: checksum(v) for k, v in binaries.items()},
              "harness_sha256": checksum(Path(__file__)), "seed_embedding_cache": cache_stats, "seed": SEED, "model": MODEL, "dimension": 768,
              "graph_mode": "exact_snapshot" if args.exact_graph else "wal_rebuild",
              "graph_fingerprints": graphs,
              "notes_per_owner": notes_per_owner, "conditions": DENSITIES, "results": results,
              "protocol": "Synthetic exact duplication of project notes across owners. Unmodified fixture and gold. "
                          "Each database and vector snapshot is byte-identical before A/B startup. "
                          "All queries use the indexed authenticated MCP entry point, including normal fallback. "
                          "Alternating A/B order. Macro Recall@5 excludes unknown questions. Latency p95 uses nearest rank."}
    if args.exact_graph and report["binary_sha256"]["baseline"] == report["binary_sha256"]["candidate"]:
        report["aa_ranking_check"] = check_paired_rankings(output, fixture["cases"])
    fq.write_json(output / "report.json", report)
    if (control := report.get("aa_ranking_check")) and control["divergent"]:
        raise RuntimeError(f"exact-graph A/A ranking mismatch: {control['divergent']}; see {output / 'queries.jsonl'}")
    print(json.dumps(results, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("baseline", "candidate", "output-dir"):
        parser.add_argument("--" + flag, type=Path, required=True)
    parser.add_argument("--exact-graph", action="store_true",
                        help="Publish a complete HNSW snapshot for each density and require both arms to restore it unchanged.")
    asyncio.run(run(parser.parse_args()))
