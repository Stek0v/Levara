#!/usr/bin/env python3
"""A/B authenticated, closed-loop recall load on the frozen owner-density fixture.

Run --profile sql and --profile indexed separately. Use pg-confirm for the
reverse-order PostgreSQL indexed ordinary/c8 check. Inputs are the stopped
baseline/ store from memory_owner_density.py and the public LoCoMo10 JSON.
By default each cell measures 128 requests (32 exact keys and 96 factual questions)
after warming each unique query. At concurrency eight each lane has its own
authenticated session. All eight lanes share one owner for the ordinary and
5,000-note workloads, or use eight of 24 owners for the crowded workload.
End-to-end timings include client HTTP, authentication, search and decoding.
The separate direct embedding measurements have their own queue and budget.
Start from a fresh output directory. Requires Python requests, bcrypt, psycopg
and PostgreSQL server binaries. Indexed runs start from fully indexed collections.
fixed-live and fixed-replay exercise eight clients for one owner, using snapshots
from memory_owner_density.py --exact-graph. Playback serves recorded, byte-exact
embedding responses. Only the SQL profile creates the extra 5,000-row workload.
"""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager, nullcontext
import json
import math
import os
from pathlib import Path
import secrets
import shutil
import socket
import sqlite3
import subprocess
import tempfile
import time

import bcrypt
import psycopg
import requests

from memory_owner_density import ENDPOINT, MODEL, checksum, graph_fingerprints, check_snapshot_log
from recall_embedding_replay import replay_embeddings
from memory_retrieval_public import Recall, SOURCES
from policy_live import origin
from factual_quality import FIXTURE, load_fixture


COLS = "id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at"
ORDINARY = "owner_density_1"
CROWDED = "owner_density_24"
LARGE = "load_5000"
LANES = 8


def idle_index_jobs(dsn, db_path):
    with closing(psycopg.connect(dsn) if dsn else sqlite3.connect(db_path)) as db:
        counts = dict(db.execute("SELECT status, count(*) FROM memory_index_jobs GROUP BY status").fetchall())
    if set(counts) - {"completed"}:
        raise RuntimeError(f"fixed graph requires an idle index queue: {counts}")
    return counts


def prepare_store(snapshot, db_path, locomo, password, *, include_large=True):
    if include_large and checksum(locomo) != SOURCES["locomo"][1]:
        raise ValueError("LoCoMo data does not match the pinned source")
    wal = snapshot / "levara.db-wal"
    if wal.exists() and wal.stat().st_size:
        raise ValueError("source snapshot requires a checkpoint")
    with (
        sqlite3.connect((snapshot / "levara.db").as_uri() + "?mode=ro&immutable=1", uri=True) as src,
        sqlite3.connect(db_path) as db,
    ):
        src.backup(db)
        # Arms copy this single temporary database file after the credentials change.
        db.execute("PRAGMA journal_mode=DELETE")
        if db.execute("SELECT count(*) FROM users WHERE email LIKE '%@density.invalid'").fetchone() != (24,):
            raise ValueError("expected a 24-owner synthetic density fixture")
        db.execute(
            "UPDATE users SET hashed_password=? WHERE email LIKE '%@density.invalid'",
            (bcrypt.hashpw(password.encode(), bcrypt.gensalt()).decode(),),
        )
        if not include_large:
            return  # Fixed-graph runs contain only fully indexed source collections.
        (owner,) = db.execute("SELECT id FROM users WHERE email='owner-0@density.invalid'").fetchone()
        rows = list(db.execute(f"SELECT {COLS} FROM memories WHERE collection_name=?", (ORDINARY,)))
        if len(rows) != 58 or any(row[4] != owner for row in rows):
            raise ValueError("unexpected ordinary fixture")
        rows = [("load-" + row[0], *row[1:5], LARGE, *row[6:]) for row in rows]
        for item in json.loads(locomo.read_text()):
            for key, session in item["conversation"].items():
                if key.startswith("session_") and isinstance(session, list):
                    for turn in session:
                        i = len(rows)
                        if i < 5000:
                            rows.append(
                                (
                                    f"passage-{i}",
                                    f"passage-{i}",
                                    turn["speaker"] + ": " + turn["text"],
                                    "project",
                                    owner,
                                    LARGE,
                                    "dialogue",
                                    "fact",
                                    "2026-01-01",
                                    "2026-01-01",
                                )
                            )
        if len(rows) != 5000:
            raise ValueError("short LoCoMo fixture")
        db.executemany(f"INSERT INTO memories({COLS}) VALUES({','.join('?' for _ in range(10))})", rows)
        db.commit()


@contextmanager
def pg_cluster(pgbin, root):
    pgdata = root / "pgdata"

    def command(program, *args):
        subprocess.run([pgbin / program, *args], check=True, cwd=root, stdout=subprocess.DEVNULL)

    command("initdb", "-D", pgdata, "-U", "bench", "-A", "trust", "--encoding=UTF8", "--locale=C")
    command("pg_ctl", "-D", pgdata, "-o", f"-h '' -k {root} -p 19474", "-l", root / "pg.log", "-w", "start")
    try:
        yield f"host={root} port=19474 dbname=postgres user=bench sslmode=disable"
    finally:
        command("pg_ctl", "-D", pgdata, "-m", "fast", "-w", "stop")


@contextmanager
def server(binary, work, dsn, db_path, port, indexed, signing_key, *, endpoint=ENDPOINT, exact_graph=False):
    with socket.socket() as check:
        if check.connect_ex(("127.0.0.1", port)) == 0:
            raise RuntimeError(f"port {port} occupied")
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR") if k in os.environ}
    env.update(
        DB_PROVIDER="postgres" if dsn else "sqlite",
        DB_PATH=str(db_path),
        LEVARA_MCP_TOOLSET="full",
        JWT_SECRET=signing_key,
        RATE_LIMIT_AUTH_MAX="10000",
        RATE_LIMIT_USER_MAX="100000",
    )
    profile = "standalone-embed" if indexed else "standalone"
    cmd = [
        binary,
        f"-profile={profile}",
        "-host=127.0.0.1",
        f"-port={port}",
        "-grpc-port=0",
        "-dim=768",
        "-require-auth=true",
        "-data-dir=" + str(work / "vectors"),
        "-mcp-audit-log=" + str(work / "audit"),
    ]
    if exact_graph:
        cmd.append("-hnsw-snapshots=true")
    if dsn:
        cmd.append("-pg-url=" + dsn)
    if indexed:
        cmd.extend(
            [
                "-embed-endpoint=" + endpoint,
                "-embed-model=" + MODEL,
                "-embed-require=true",
                "-embed-keepalive-interval=0",
            ]
        )
    url = f"http://127.0.0.1:{port}"
    with (work / "service.log").open("w") as log:
        proc = subprocess.Popen(cmd, env=env, cwd=work, stdout=log, stderr=log)
        try:
            for _ in range(120):
                if proc.poll() is not None:
                    raise RuntimeError("Levara startup failed")
                try:
                    if requests.get(url + "/health", timeout=1).ok:
                        break
                except requests.RequestException:
                    pass
                time.sleep(0.25)
            else:
                raise RuntimeError("health timed out")
            yield url
        finally:
            proc.terminate()
            proc.wait(timeout=60)


def import_pg(dsn, template):
    with sqlite3.connect(template) as db, psycopg.connect(dsn) as pg, pg.cursor() as cur:
        for table, columns in (
            ("principals", "id,type"),
            ("users", "id,email,hashed_password"),
            ("memories", COLS),
        ):
            with cur.copy(f"COPY {table} ({columns}) FROM STDIN") as stream:
                for row in db.execute(f"SELECT {columns} FROM {table}"):
                    stream.write_row(row)
        cur.execute("ANALYZE memories")


def canonical(db):
    return {
        row[0]: tuple(row[1:])
        for row in db.execute("SELECT id,key,value,owner_id,collection_name,room,hall FROM memories")
    }


def task(i, cases, facts):
    query = facts[i % len(facts)]["key"] if i % 4 == 0 else cases[i % len(cases)]["query"]
    return query, "key" if i % 4 == 0 else "question"


def stats(samples, seconds):
    vals = sorted(r["ms"] for r in samples if "error" not in r)
    return {
        "attempts": len(samples),
        "errors": len(samples) - len(vals),
        "seconds": round(seconds, 3),
        "ok_rps": round(len(vals) / seconds, 2),
        "empty": sum(r.get("hits") == 0 for r in samples),
        **{
            f"p{q}_ms": round(vals[math.ceil(len(vals) * q / 100) - 1], 2) if vals else None
            for q in (50, 95, 99)
        },
    }


def exercise(clients, owner_ids, gold, scope, fixture, concurrency, count):
    def execute(i):
        lane = i % LANES
        query, kind = task(i, fixture["cases"], fixture["facts"])
        start = time.perf_counter()
        try:
            hits = clients[lane].query(scope, query)
            end = time.perf_counter()
            ids = [r["id"] for r in hits]
            violations = sum(
                gold.get(r["id"])
                != (r.get("key"), r.get("value"), owner_ids[lane], scope, r.get("room"), r.get("hall"))
                or r.get("owner_id") != owner_ids[lane]
                or bool(r.get("superseded_by"))
                or r.get("supersession_state", "active") != "active"
                for r in hits
            )
            if violations or len(set(ids)) != len(ids):
                raise ValueError("canonical row, scope, lifecycle or duplicate ID violation")
            return {"i": i, "kind": kind, "ms": round(1000 * (end - start), 3), "hits": len(hits)}
        except Exception as error:
            return {
                "i": i,
                "kind": kind,
                "ms": round(1000 * (time.perf_counter() - start), 3),
                "error": type(error).__name__ + ": " + str(error)[:160],
            }

    # Warm the full fixed working set once per cell, excluded from measurements.
    seen = set()
    for i in range(count):
        query, _ = task(i, fixture["cases"], fixture["facts"])
        if query not in seen:
            seen.add(query)
            warm = execute(i)
            if "error" in warm:
                raise RuntimeError("failed warm-up: " + warm["error"])

    def lane_requests(lane):
        return [execute(i) for i in range(lane, count, LANES)]

    with ThreadPoolExecutor(max_workers=concurrency) as pool:
        start = time.perf_counter()
        if concurrency == 1:
            rows = [execute(i) for i in range(count)]
        else:
            rows = [row for block in pool.map(lane_requests, range(LANES)) for row in block]
        elapsed = time.perf_counter() - start
    return stats(rows, elapsed), sorted(rows, key=lambda x: x["i"])


def measure(url, scope, password, gold, fixture, indexed, levels, count):
    clients, owners = [], []
    try:
        for lane in range(LANES):
            slot = lane if scope == CROWDED else 0
            email = f"owner-{slot}@density.invalid"
            res = requests.post(
                url + "/api/v1/auth/login", json={"email": email, "password": password}, timeout=10
            )
            res.raise_for_status()
            headers = {"Authorization": "Bearer " + res.json()["access_token"]}
            me = requests.get(url + "/api/v1/auth/me", headers=headers, timeout=10)
            me.raise_for_status()
            if me.json()["email"] != email:
                raise RuntimeError("wrong authenticated principal")
            owners.append(me.json()["id"])
            client = Recall(origin(url), headers, 30)
            clients.append(client)
            client.connect()
        info = clients[0].rpc("tools/call", {"name": "runtime_stats", "arguments": {}})
        state = info.get("structuredContent") or json.loads(info["content"][0]["text"])
        vectors = {r["name"]: r for r in (state.get("collections") or [])}
        if indexed and vectors.get("_memories_" + scope, {}).get("records") != (
            1392 if scope == CROWDED else 58
        ):
            raise RuntimeError("vector readiness failed: " + scope)
        if not indexed and vectors:
            raise RuntimeError("unexpected vector collection in SQL profile")
        return {c: exercise(clients, owners, gold, scope, fixture, c, count) for c in levels}
    finally:
        for client in clients:
            client.close()


def measure_embedder(fixture, count):
    """Measure the independent HTTP embedding path with its own concurrency queue."""

    def call(i):
        query, kind = task(i, fixture["cases"], fixture["facts"])
        start = time.perf_counter()
        response = requests.post(ENDPOINT, json={"model": MODEL, "input": [query]}, timeout=30)
        response.raise_for_status()
        if len(response.json()["data"][0]["embedding"]) != 768:
            raise ValueError("unexpected embedding dimension")
        return {"i": i, "kind": kind, "ms": 1000 * (time.perf_counter() - start)}

    samples = []
    metrics = {}
    for concurrency in (1, LANES):
        seen = set()
        for i in range(count):
            query, _ = task(i, fixture["cases"], fixture["facts"])
            if query not in seen:
                seen.add(query)
                call(i)
        with ThreadPoolExecutor(max_workers=concurrency) as pool:
            start = time.perf_counter()
            rows = list(pool.map(call, range(count)))
            metrics[concurrency] = stats(rows, time.perf_counter() - start)
            samples.extend({**row, "concurrency": concurrency} for row in rows)
    return {"model": MODEL, "metrics": metrics, "samples": samples}


def run(args):
    fixture = load_fixture()
    args.output.mkdir(parents=True, exist_ok=False)
    focused = args.profile in ("fixed-live", "fixed-replay")
    confirmation = args.profile == "pg-confirm"
    indexed = args.profile != "sql"
    levels = (LANES,) if confirmation or focused else (1, LANES)
    scopes = (ORDINARY, CROWDED) if indexed else (ORDINARY, CROWDED, LARGE)
    if confirmation or focused:
        scopes = (ORDINARY,)
    if indexed:
        health = requests.get(ENDPOINT.replace("/v1/embeddings", "/health"), timeout=5)
        health.raise_for_status()
        if health.json().get("model") != MODEL or health.json().get("dim") != 768:
            raise ValueError("unexpected embedding sidecar")
    summary = {
        "profile": args.profile,
        "requests_per_cell": args.requests_per_cell,
        "concurrency": levels,
        "fixture_sha256": checksum(FIXTURE),
        "source_snapshot_sha256": checksum(args.snapshot / "levara.db"),
        "binary_sha256": {k: checksum(getattr(args, k)) for k in ("baseline", "candidate")},
        "cells": [],
    }
    with tempfile.TemporaryDirectory(prefix="levara-load-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        template = root / "template.db"
        password = secrets.token_urlsafe(32)
        signing_key = secrets.token_hex(32)
        prepare_store(args.snapshot, template, args.locomo, password, include_large=not indexed)
        with sqlite3.connect(template) as db:
            gold = canonical(db)
        summary["collections"] = dict(Counter(row[3] for row in gold.values()))
        summary["source_chars"] = {
            scope: sum(len(row[1]) for row in gold.values() if row[3] == scope)
            for scope in (ORDINARY, CROWDED, LARGE)
        }
        queries = [task(i, fixture["cases"], fixture["facts"])[0] for i in range(args.requests_per_cell)]
        # Standalone embedding preflight may request a startup vector as well.
        playback = (replay_embeddings(ENDPOINT, MODEL, queries + ["startup-check"])
                    if args.profile == "fixed-replay" else nullcontext((ENDPOINT, {}, {})))
        with pg_cluster(args.pgbin, root) as dsn, playback as (endpoint, replay_counts, vectors):
            if focused:
                summary["source_graphs"] = graph_fingerprints(args.snapshot, len(fixture["facts"]))
            if vectors:
                summary["embedding_response_sha256"] = vectors
            work = root / "pg-init"
            work.mkdir()
            with server(args.baseline, work, dsn, template, 18472, False, signing_key):
                pass
            import_pg(dsn, template)
            with psycopg.connect(dsn) as pg:
                if canonical(pg) != gold:
                    raise ValueError("PostgreSQL source rows differ")
            for engine in ("postgres",) if confirmation else ("sqlite", "postgres"):
                arms = (
                    ("baseline", "candidate")
                    if engine == "sqlite" or confirmation
                    else ("candidate", "baseline")
                )
                for arm in arms:
                    work = root / (engine + "-" + arm)
                    work.mkdir()
                    db_path = work / "levara.db"
                    if engine == "sqlite":
                        shutil.copyfile(template, db_path)
                    if indexed:
                        shutil.copytree(args.snapshot / "vectors", work / "vectors")
                    graphs = graph_fingerprints(work, len(fixture["facts"])) if focused else {}
                    arm_dsn = dsn if engine == "postgres" else None
                    if focused:
                        before_jobs = idle_index_jobs(arm_dsn, db_path)
                    with server(
                        getattr(args, arm),
                        work,
                        arm_dsn,
                        db_path,
                        18472,
                        indexed,
                        signing_key, endpoint=endpoint, exact_graph=focused,
                    ) as url:
                        for scope in scopes:
                            result = measure(url, scope, password, gold, fixture, indexed, levels, args.requests_per_cell)
                            for c, (metrics, rows) in result.items():
                                label = {"engine": engine, "arm": arm, "scope": scope, "concurrency": c}
                                summary["cells"].append({**label, **metrics})
                                with (args.output / "samples.jsonl").open("a") as out:
                                    for row in rows:
                                        out.write(json.dumps({**label, **row}) + "\n")
                                print(engine, arm, scope, c, metrics, flush=True)
                            (args.output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
                    if focused:
                        after_jobs = idle_index_jobs(arm_dsn, db_path)
                        if before_jobs != after_jobs:
                            raise RuntimeError(f"{engine}/{arm}: index queue changed during load")
                        summary.setdefault("index_jobs", {})[f"{engine}/{arm}"] = after_jobs
                        check_snapshot_log(work, "service")
                        if graph_fingerprints(work, len(fixture["facts"])) != graphs:
                            raise RuntimeError(f"{engine}/{arm}: graph rebuilt during load")
                        if any(v["snapshot_sha256"] != summary["source_graphs"][k]["snapshot_sha256"] for k, v in graphs.items()):
                            raise RuntimeError("copied HNSW graph differs")
            if vectors:
                summary["embedding_replay_counts"] = dict(replay_counts)
                # Per arm: startup-check, a warm-up for each distinct query, then measured calls.
                expected_hits = len(summary["cells"]) * (1 + len(set(queries)) + args.requests_per_cell)
                if replay_counts.get("miss") or replay_counts.get("hit", 0) != expected_hits:
                    raise RuntimeError(f"incomplete vector playback: {replay_counts}")
            (args.output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    if args.profile == "indexed":
        (args.output / "embedder.json").write_text(json.dumps(measure_embedder(fixture, args.requests_per_cell), indent=2) + "\n")
    if any(cell["errors"] for cell in summary["cells"]):
        raise RuntimeError("load run had errors")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("baseline", "candidate", "snapshot", "pgbin", "output"):
        parser.add_argument("--" + flag, required=True, type=lambda x: Path(x).resolve())
    parser.add_argument("--locomo", type=Path, help="Frozen LoCoMo input for the SQL profile")
    parser.add_argument("--profile", choices=["sql", "indexed", "pg-confirm", "fixed-live", "fixed-replay"], required=True)
    parser.add_argument("--requests-per-cell", type=int, default=128, help="Measured requests per arm and cell (default 128)")
    args = parser.parse_args()
    if args.profile == "sql" and args.locomo is None:
        parser.error("--profile sql requires --locomo")
    if args.requests_per_cell < LANES:
        parser.error(f"--requests-per-cell must be at least {LANES} to exercise every lane")
    run(args)
