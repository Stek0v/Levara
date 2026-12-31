#!/usr/bin/env python3
"""Offline migration lab. No existing registry or project is used."""

from array import array
from contextlib import closing, contextmanager
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
import os
from pathlib import Path
import signal
import sqlite3
import subprocess
import sys
import tempfile
from threading import Event, Thread
from time import perf_counter

from project_idle import usage
from project_personal_integrity import api, call, listing, personal, process, require, wait_for
from project_personal_semantic import CASES, SHA, MODEL, encoder, post, short, metrics, rank

TARGET = "embeddinggemma-2-q8_0-plain768"


def corpus(n):
    rows = [(f"m{i:02}", value) for i, (value, _) in enumerate(CASES)]
    subjects = "сборки реплики задачи теги отчёты файлы события блокировки узлы ключи страницы шаблоны сессии индексы вложения проекты".split()
    actions = "добавлены обновлены отложены проверены удалены исправлены выгружены восстановлены".split()
    for i in range(len(rows), n):
        rows.append((f"p{i:05}", f"{subjects[i % 16]} {actions[(i // 16) % 8]} {i // 128}"))
    return rows


def precompute(root, weights, n):
    # Reuse the same actual encoder outputs for both widths and fault injection.
    with weights.open("rb") as f:
        require(hashlib.file_digest(f, "sha256").hexdigest() == SHA, "wrong weights")
    texts = [k + " " + v for k, v in corpus(n)]
    start = perf_counter()
    with encoder(root, weights, "768") as model, (root / "vectors").open("xb") as out:
        before = usage(model.pid)
        peak = before["rss"]
        for pos in range(0, n, 32):
            for vector in post(model.port_full, texts[pos : pos + 32]):
                array("f", vector).tofile(out)
            peak = max(peak, usage(model.pid)["rss"])
            if pos % 1024 == 0:
                print(pos, round(perf_counter() - start, 1), flush=True)
        result = dict(
            n=n,
            elapsed_s=round(perf_counter() - start, 3),
            model_cpu_s=round(usage(model.pid)["cpu_s"] - before["cpu_s"], 3),
            model_rss_mib=round(peak / 2**20, 2),
            gguf_sha256=SHA,
        )
        (root / "build.json").write_text(json.dumps(result))
        print(result)


def tree(data):
    return {
        str(f.relative_to(data)): hashlib.sha256(f.read_bytes()).hexdigest()
        for f in data.rglob("*")
        if f.is_file()
    }


class Replay(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        srv = self.server
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        texts = body["input"]
        require(body["model"] in (MODEL, TARGET), "wrong model")
        if all(t in srv.docs for t in texts):
            srv.seen.extend(texts)
            if srv.block and len(srv.seen) > srv.stop_at:
                srv.hit.set()
                srv.resume.wait(90)
                return
            vectors = [srv.docs[t] for t in texts] if srv.cache else post(srv.port_full, texts)
        else:
            require(all(t in srv.questions for t in texts), "unknown text")
            srv.asked.extend(texts)
            vectors = post(srv.port_full, texts)
        result = [
            dict(index=i, embedding=short(v) if body["model"] == MODEL or srv.bad else list(v))
            for i, v in enumerate(vectors)
        ]
        out = json.dumps(dict(model=body["model"], data=result)).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)


def seed_vectors(sock, srv, rows):
    for pos in range(0, len(rows), 256):
        records = [
            dict(
                id=k,
                vector=short(srv.docs[k + " " + v]),
                metadata=dict(memory_id=k, key=k, value=v, type="fact", owner_id="", collection="local"),
            )
            for k, v in rows[pos : pos + 256]
        ]
        result = api(sock, "batch_insert", dict(collection="_memories_local", records=records))
        require(result["inserted"] == len(records), result)
    api(sock, "batch_insert", dict(collection="raw", records=records[:1]))


def seed_sql(dbfile, rows):
    with closing(sqlite3.connect(dbfile, uri=True)) as db:
        db.executemany(
            """INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
        VALUES(?,?,?,'fact','','local','memory','fact','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')""",
            [(k, k, v) for k, v in rows],
        )
        db.commit()


def scenario(binary, root, model, srv, rows, faults=False):
    state, project = root / "state", root / "project"
    project.mkdir(parents=True)
    env = {"HOME": str(root)}
    data = project / ".levara/data"
    dbfile = (data / "levara.db").as_uri() + "?mode=rw"
    url = f"http://127.0.0.1:{srv.server_port}/v1/embeddings"

    def args(dim):
        return [
            "-embed-endpoint",
            url,
            "-embed-model",
            MODEL if dim == 128 else TARGET,
            "-embed-dim",
            str(dim),
        ]

    @contextmanager
    def registry(dim):
        with process([binary, "personal", "serve", "-state", state, *args(dim)], root, env):
            wait_for(lambda: (state / "registry.sock").is_socket())
            yield

    with registry(128), personal(state, project=str(project)) as sock:
        uid = next(iter(listing(state)))
        cmd = [binary, "personal", "migrate", "-state", state, "-id", uid, *args(768)]

        def refuse(reason):
            p = subprocess.run(cmd, cwd=root, env=env, capture_output=True, timeout=60)
            require(p.returncode and reason in p.stderr, (reason, p.stderr[-500:]))

        refuse(b"active writer")
        seed_vectors(sock, srv, rows)
    seed_sql(dbfile, rows)
    print("seeded", len(rows), flush=True)

    def evaluate(dim):
        times, ranks = [], []
        with registry(dim):
            start = perf_counter()
            with personal(state, id=uid) as sock:
                opened = (perf_counter() - start) * 1000
                pid = listing(state)[uid]["pid"]
                before = usage(pid)
                peak = before["rss"]
                model0 = usage(model.pid)
                for i, (_, query) in enumerate(CASES):
                    t = perf_counter()
                    hits = call(sock, "recall_memory", collection="local", query=query)["results"] or []
                    times.append((perf_counter() - t) * 1000)
                    keys = [h["key"] for h in hits]
                    require(
                        all(h["key"] == h["id"] and table[h["key"]] == h["value"] for h in hits), "stale hit"
                    )
                    ranks.append(rank(keys, f"m{i:02}"))
                    peak = max(peak, usage(pid)["rss"])
                end = usage(pid)
                require(sum(r > 0 for r in ranks) > 0, "empty retrieval")
                return dict(
                    open_ms=round(opened, 2),
                    worker_open_cpu_s=round(before["cpu_s"], 3),
                    worker_reads_cpu_s=round(end["cpu_s"] - before["cpu_s"], 3),
                    encoder_reads_cpu_s=round(usage(model.pid)["cpu_s"] - model0["cpu_s"], 3),
                    rss_mib=round(peak / 2**20, 2),
                    quality=metrics(ranks),
                    **{
                        f"p{p}_ms": round(sorted(times)[math.ceil(p * len(times) / 100) - 1], 2)
                        for p in (50, 95, 99)
                    },
                )

    table = dict(rows)
    before = tree(data)
    if faults:
        srv.hit.clear()
        srv.resume.clear()
        srv.stop_at = len(rows) // 2
        srv.bad = True
        refuse(b"dimension")
        srv.bad = False
        require(tree(data) == before, "dimension failure changed source")
        # A child-only file limit forces a failed write without filling the host disk.
        if len(rows) >= 4096:
            limit = max(f.stat().st_size for f in data.rglob("*") if f.is_file()) + 2**20
            helper = "import os,resource,sys;limit=int(sys.argv[1]);resource.setrlimit(resource.RLIMIT_FSIZE,(limit,limit));os.execv(sys.argv[2],sys.argv[2:])"
            fail = subprocess.run(
                [sys.executable, "-c", helper, str(limit), *cmd],
                cwd=root,
                env=env,
                capture_output=True,
                timeout=90,
            )
            require(
                fail.returncode in (-signal.SIGXFSZ, 128 + signal.SIGXFSZ)
                or b"file too large" in fail.stderr,
                fail.stderr[-500:],
            )
            require(tree(data) == before, "file size failure changed source")
        srv.seen.clear()
        srv.block = True
        with subprocess.Popen(cmd, cwd=root, env=env) as proc:
            try:
                require(srv.hit.wait(90), "did not reach migration midpoint")
            finally:
                proc.kill()
                srv.resume.set()
                srv.block = False
            require(proc.wait() == -9, "not killed")
        require(tree(data) == before, "crash changed source")
    old = evaluate(128)
    print("old", old, flush=True)
    if faults:
        # Leave a committed change in SQLite WAL, bypassing normal last-close checkpoint.
        writer = """
import os,sqlite3,sys
db=sqlite3.connect(sys.argv[1],uri=True)
db.execute("PRAGMA journal_mode=WAL")
db.execute("UPDATE memories SET room='recovered' WHERE id='m00'")
db.commit()
os._exit(0)
"""
        subprocess.run([sys.executable, "-c", writer, dbfile], check=True, cwd=root, env=env)
        require((data / "levara.db-wal").stat().st_size > 32, "expected uncheckpointed SQLite WAL")
        with closing(sqlite3.connect(dbfile + "&immutable=1", uri=True)) as db:
            require(
                db.execute("SELECT room FROM memories WHERE id='m00'").fetchone() == ("memory",),
                "change already checkpointed",
            )
    before = tree(data)
    srv.seen.clear()
    replay = len(rows) in (4096, 16384)
    srv.cache = replay
    start = perf_counter()
    model0 = usage(model.pid)
    with subprocess.Popen(cmd, cwd=root, env=env, stdout=subprocess.PIPE) as p:
        if faults:
            # Lose the acknowledgement after the exchange, then recover from disk.
            p.stdout.close()
        _, status, ru = os.wait4(p.pid, 0)
        p.returncode = os.waitstatus_to_exitcode(status)
        if faults:
            require(p.returncode == -signal.SIGPIPE, ("expected SIGPIPE", p.returncode))
            receipts = list(data.parent.glob(".migration-*/migration.json"))
            require(len(receipts) == 1, "missing or ambiguous receipt")
            receipt = json.loads(receipts[0].read_text())
        else:
            require(p.returncode == 0, "migration failed")
            receipt = json.load(p.stdout)
    elapsed = perf_counter() - start
    cpu = usage(model.pid)["cpu_s"] - model0["cpu_s"]
    srv.cache = True
    require(receipt["id"] == uid and receipt["collections"] == {"local": len(rows)}, receipt)
    require(sorted(srv.seen) == sorted(k + " " + v for k, v in rows), "wrong input inventory")
    backup = Path(receipt["backup"])
    require(tree(backup) == before, "rollback copy mismatch")
    after = tree(data)
    require(
        all(after[k] == v for k, v in before.items() if k.startswith("personal/collections/raw/")),
        "raw changed",
    )
    refuse(b"incompatible memory index")
    require(tree(data) == after, "repeat changed data")
    if faults:
        with closing(sqlite3.connect(dbfile, uri=True)) as db:
            require(
                db.execute("SELECT room FROM memories WHERE id='m00'").fetchone() == ("recovered",),
                "missing committed WAL change",
            )
    new = evaluate(768)
    if faults:
        with registry(768):
            start = perf_counter()
            with personal(state, id=uid) as sock:
                new["second_open_ms"] = round((perf_counter() - start) * 1000, 2)
                first = rows[0]
                hits = call(sock, "recall_memory", collection="local", query=first[0])["results"]
                require(
                    hits[0]["id"] == first[0] and hits[0]["value"] == first[1], "missing after second open"
                )
    require(tree(backup) == before, "backup changed after reopen")
    result = dict(
        n=len(rows),
        before=old,
        after=new,
        migration=dict(
            documents="replay" if replay else "live",
            elapsed_s=round(elapsed, 3),
            cli_cpu_s=round(ru.ru_utime + ru.ru_stime, 3),
            peak_rss_mib=round(ru.ru_maxrss / 2**20, 2),
            model_cpu_s=round(cpu, 3),
        ),
        backup_equal=True,
        raw_equal=True,
        active_and_repeat_refused=True,
        bad_dimension_and_sigkill_retried=faults,
        ack_lost=faults,
        sqlite_wal_recovered=faults,
        file_limit_retried=faults and len(rows) >= 4096,
    )
    print("result", result, flush=True)
    return result


@contextmanager
def replay_encoder(root, weights, cache, sizes):
    with encoder(root, weights, "768") as model, ThreadingHTTPServer(("127.0.0.1", 0), Replay) as srv:
        srv.port_full = model.port_full
        srv.bad = srv.block = False
        srv.cache = True
        srv.seen, srv.asked = [], []
        srv.hit, srv.resume = Event(), Event()
        srv.questions = {q for _, q in CASES}
        rows = corpus(max(sizes))
        with (cache / "vectors").open("rb") as f:
            srv.docs = {k + " " + v: array("f", f.read(768 * 4)) for k, v in rows}
        require(all(len(v) == 768 for v in srv.docs.values()), "short cache")
        Thread(target=srv.serve_forever, daemon=True).start()
        try:
            yield model, srv, rows
        finally:
            srv.shutdown()


def lab(binary, weights, cache, sizes):
    with tempfile.TemporaryDirectory(prefix="lv-mig-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        with replay_encoder(root, weights, cache, sizes) as (model, srv, rows):
            try:
                return [
                    scenario(binary, root / str(n), model, srv, rows[:n], n in (64, 4096, 16384))
                    for n in sizes
                ]
            except BaseException:
                for f in root.glob("*/log"):
                    print(f.read_text()[-900:], file=sys.stderr)
                raise


def exact(weights, cache, sizes):
    # Compare MCP with the same labelled questions ranked by exhaustive cosine.
    with tempfile.TemporaryDirectory(prefix="lv-exact-", dir="/tmp") as tmp:
        with encoder(Path(tmp).resolve(), weights, "768") as model:
            queries = post(model.port_full, [q for _, q in CASES])
    results = {str(n): {} for n in sizes}
    for dim in (128, 768):
        with (cache / "vectors").open("rb") as f:
            docs = [array("f", f.read(768 * 4)) for _ in range(max(sizes))]
        if dim == 128:
            docs = [array("f", short(v)) for v in docs]
        ranks = {n: [] for n in sizes}
        for target, query in enumerate(queries):
            q = short(query) if dim == 128 else query
            scores = [math.sumprod(q, v) for v in docs]
            for n in sizes:
                pos = 1 + sum(x > scores[target] for x in scores[:n])
                ranks[n].append(pos if pos <= 10 else 0)
        for n in sizes:
            results[str(n)][str(dim)] = metrics(ranks[n])
    return results


def report(build, results, control):
    return dict(model=build, platform="macOS arm64", queries=len(CASES), runs=results, exact=control)


if __name__ == "__main__":
    binary, weights = map(lambda x: Path(x).resolve(strict=True), sys.argv[1:3])
    with tempfile.TemporaryDirectory(prefix="lv-enc-", dir="/tmp") as tmp:
        cache = Path(tmp).resolve()
        sizes = [64, 4096, 8192, 16384]
        precompute(cache, weights, max(sizes))
        result = report(
            json.loads((cache / "build.json").read_text()),
            lab(binary, weights, cache, sizes),
            exact(weights, cache, sizes),
        )
        with Path(sys.argv[3]).open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
