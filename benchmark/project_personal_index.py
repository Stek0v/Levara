#!/usr/bin/env python3
"""Check paused, resumed and interrupted Personal indexing on disposable data."""

from contextlib import closing, contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import sqlite3
import sys
import tempfile
from threading import Event, Thread
import time

from project_personal_integrity import (
    TEXT,
    api,
    call,
    digest,
    listing,
    memory,
    personal,
    process,
    require,
    wait_for,
)

VECTOR = [1] + [0] * 127
EMPTY_URL = 'batch [0:1]: embedding provider failed: http request: Post "": unsupported protocol scheme ""'


class Encoder(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        require(body["model"] == "lab-128" and self.path == "/v1/embeddings", body)
        self.server.calls.extend(body["input"])
        require(self.server.release.wait(30), "provider blocked")
        data = [dict(index=i, embedding=VECTOR) for i in range(len(body["input"]))]
        try:
            self.send_response(200)
            self.end_headers()
            self.wfile.write(json.dumps(dict(model=body["model"], data=data)).encode())
        except (BrokenPipeError, ConnectionResetError):
            pass  # The worker is deliberately killed during one request.


def run(binary, root, provider):
    state, project = root / "state", root / "project"
    project.mkdir()
    url = f"http://127.0.0.1:{provider.server_port}/v1/embeddings"
    database = (project / ".levara/data/levara.db").as_uri() + "?mode=rw"
    calls = provider.calls

    @contextmanager
    def registry(enabled=False):
        args = [binary, "personal", "serve", "-state", state]
        if enabled:
            args.extend(["-embed-endpoint", url, "-embed-model", "lab-128"])
        env = dict(HOME=str(root), EMBEDDING_ENDPOINT=url, EMBEDDING_MODEL="lab-128")
        with process(args, root, env):
            wait_for(lambda: (state / "registry.sock").is_socket())
            yield

    def jobs():
        with closing(sqlite3.connect(database, uri=True)) as db:
            db.row_factory = sqlite3.Row
            return {r["id"]: dict(r) for r in db.execute("SELECT * FROM memory_index_jobs")}

    def paused(expected):
        before = list(calls)
        with registry(), personal(state, id=uid):
            time.sleep(1)
            require(jobs() == expected and calls == before, "paused queue changed")
        require(jobs() == expected, "shutdown changed queue")

    def verify(sock, value, deleted=False):
        wait_for(lambda: all(r["status"] == "completed" for k, r in jobs().items() if k != other))
        rows = api(sock, "search", dict(collection="_memories_local", vector=VECTOR, k=10))["results"]
        expected = {old["pin"]: value}
        if not deleted:
            expected[changed] = TEXT
        require(
            len(rows) == len(expected) and {r["id"]: r["metadata"]["value"] for r in rows} == expected, rows
        )
        require(jobs()[other] == seeded[other], "unrelated dead letter changed")

    with registry(), personal(state, project=str(project)) as sock:
        uid = next(iter(listing(state)))
        old, changed = memory(sock)
        call(sock, "save_memory", key="hold", value="blocked", collection="local", room="memory", hall="fact")
        initial = jobs()
        require(
            len(initial) == 7
            and all(r["status"] == "pending" and r["attempts"] == 0 for r in initial.values()),
            initial,
        )
    paused(initial)
    require(not calls, calls)

    # Simulate both legacy empty-URL failures and an unrelated terminal error.
    with closing(sqlite3.connect(database, uri=True)) as db, db:
        other = db.execute(
            "SELECT id FROM memory_index_jobs WHERE memory_id IN "
            "(SELECT id FROM memories WHERE key='hold')"
        ).fetchone()[0]
        db.execute(
            "UPDATE memory_index_jobs SET status='dead_letter',attempts=5,last_error='other' WHERE id=?",
            (other,),
        )
        for mid, status, count in [(old["pin"], "dead_letter", 5), (changed, "failed", 2)]:
            cursor = db.execute(
                "UPDATE memory_index_jobs SET status=?, attempts=?, last_error=?, "
                "next_run_at='2099-01-01' WHERE memory_id=?",
                (status, count, EMPTY_URL, mid),
            )
            require(cursor.rowcount == 1, mid)
    seeded = jobs()
    paused(seeded)
    with registry(True):
        with personal(state, id=uid) as sock:
            verify(sock, TEXT + "pin")
        drained = jobs()
        require(
            drained.keys() == initial.keys()
            and all(r["attempts"] == 1 for k, r in drained.items() if k != other),
            drained,
        )
        with personal(state, id=uid) as sock:
            verify(sock, TEXT + "pin")
        require(jobs() == drained and len(calls) == 2, calls)

    # Same ID, new digest. A missing-ID scan alone would skip this change.
    with registry(), personal(state, id=uid) as sock:
        call(sock, "save_memory", key="pin", value="stale", collection="local", room="memory", hall="fact")
        api(sock, "memories", dict(key="pin", value="latest", collection_name="local"))
    updated = jobs()
    require(len(updated) == 9 and drained.items() <= updated.items(), updated)
    paused(updated)
    provider.release.clear()
    with registry(True), personal(state, id=uid, kill=True):
        wait_for(lambda: len(calls) > 2)
        require(calls[2:] == ["pin latest"], calls)
    provider.release.set()
    interrupted = jobs()
    (running,) = [k for k, r in interrupted.items() if r["status"] == "running"]
    paused(interrupted)
    with registry(True), personal(state, id=uid) as sock:
        verify(sock, "latest")
    resumed = jobs()
    require(resumed.keys() == updated.keys() and resumed[running]["attempts"] == 2, resumed)
    with registry(), personal(state, id=uid) as sock:
        call(sock, "delete_memory", memory_id=changed)
    pending = jobs()
    require(len(pending) == 10 and resumed.items() <= pending.items(), pending)
    paused(pending)
    with registry(True), personal(state, id=uid) as sock:
        verify(sock, "latest", deleted=True)
    final = jobs()
    require(final.keys() == pending.keys(), final)
    require(calls[2:] == ["pin latest"] * 2, calls)
    return dict(
        server_sha256=digest(binary.read_bytes()),
        stand_sha256=digest(Path(__file__).read_bytes()),
        initial_jobs=len(initial),
        paused_changes=0,
        paused_requests=0,
        legacy_recovered=2,
        unrelated_dead_letter=1,
        initial_embeddings=2,
        completed=sum(r["status"] == "completed" for r in final.values()),
        interrupted_attempts=final[running]["attempts"],
        vectors_after_resume=2,
        vectors_after_delete=1,
    )


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-index-") as tmp, ThreadingHTTPServer(
        ("127.0.0.1", 0), Encoder
    ) as provider:
        provider.calls = []
        provider.release = Event()
        provider.release.set()
        Thread(target=provider.serve_forever, daemon=True).start()
        try:
            print(json.dumps(run(Path(sys.argv[1]).resolve(), Path(tmp), provider), indent=2))
        finally:
            provider.release.set()
            provider.shutdown()
