#!/usr/bin/env python3
"""Exercise a disposable Personal registry and its complete local data directory."""

from contextlib import closing, contextmanager
import base64
import hashlib
import os
import signal
import shutil
from http.client import HTTPConnection
import json
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import uuid

from project_personal import alive, require, wait_for


def request(sock, path, body=None):
    with closing(HTTPConnection("localhost", timeout=30)) as h:
        h.sock = socket.socket(socket.AF_UNIX)
        h.sock.settimeout(30)
        h.sock.connect(str(sock))
        h.request(
            "GET" if body is None else "POST",
            path,
            body if body is None or isinstance(body, bytes) else json.dumps(body),
            {"Content-Type": "application/json"},
        )
        response = h.getresponse()
        data = response.read()
        require(response.status in (200, 201), (path, response.status, data[:500]))
        return json.loads(data)


def api(sock, path, body=None):
    return request(sock, "/api/v1/" + path, body)


def tools(sock):
    reply = request(sock, "/mcp", dict(jsonrpc="2.0", id=1, method="tools/list", params={}))
    return {tool["name"] for tool in reply["result"]["tools"]}


def call(sock, name, /, **args):
    reply = request(
        sock, "/mcp", dict(jsonrpc="2.0", id=1, method="tools/call", params=dict(name=name, arguments=args))
    )
    require("result" in reply and not reply["result"].get("isError"), (name, reply))
    result = reply["result"]
    return result.get("structuredContent") or json.loads(result["content"][0]["text"])


@contextmanager
def process(args, root, env, killed=False):
    with (Path(env["HOME"]) / "log").open("a") as log:
        proc = subprocess.Popen(
            args, cwd=root, env=env, stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=log
        )
        try:
            yield proc
        finally:
            proc.stdin.close()
            if proc.poll() is None:
                proc.terminate()
            try:
                status = proc.wait(40)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise
            require(status == (-9 if killed else 0), (args, status))


def control(state, **req):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(60)
    s.connect(str(state / "registry.sock"))
    s.sendall(json.dumps(req).encode() + b"\n")
    with s.makefile("rb") as stream:
        result = json.loads(stream.readline())
    if "error" in result:
        s.close()
        raise RuntimeError(result["error"])
    return s, result


def listing(state):
    s, result = control(state, action="list")
    s.close()
    return result


@contextmanager
def personal(state, kill=False, **req):
    conn, opened = control(state, action="mcp", **req)
    with conn:
        pid = listing(state)[opened["id"]]["pid"]
        require(pid > 0 and alive(pid), "missing Personal worker")
        sock = opened["socket"]
        require(request(sock, "/health")["status"] == "ready", "not ready")
        require("task_validate" not in tools(sock), "unexpected task exposure in core")
        yield sock
        if kill:
            os.kill(pid, signal.SIGKILL)
        else:
            conn.sendall(b"x")
        with conn.makefile("rb") as stream:
            reply = json.loads(stream.readline())
        require(bool(reply.get("error")) == kill, reply)
        require(not alive(pid) and listing(state)[opened["id"]]["pid"] == 0, "still active")


@contextmanager
def extended(binary, project, kill=False):
    # Same binary and manifest. Only the lab opens the closed project with task tools.
    storage = project / ".levara"
    uid = json.loads((storage / "project.json").read_text())["id"]
    sock = project.parent / "extended.sock"
    sock.unlink(missing_ok=True)
    env = dict(
        DB_PROVIDER="sqlite",
        LEVARA_PROFILE="personal",
        LEVARA_MCP_TOOLSET="full",
        LEVARA_LONG_HORIZON_RUNTIME="1",
        LEVARA_COGNIFY_RESUME="0",
        JWT_SECRET=str(uuid.uuid4()),
        LEVARA_PERSONAL_SOCKET=str(sock),
        LEVARA_PERSONAL_ID=uid,
        HOME=str(project.parent),
        TMPDIR=str(project.parent),
    )
    args = [
        binary,
        "-profile=standalone",
        "-standalone",
        "-shards=1",
        "-node-id=personal",
        "-data-dir=data",
        "-port=0",
        "-grpc-port=0",
        "-hnsw-snapshots",
        "-embed-keepalive-interval=0",
        "-mcp-audit-log=-",
    ]
    with process(args, storage, env, kill) as child:
        wait_for(lambda: sock.is_socket() or child.poll() is not None)
        require(child.poll() is None and request(sock, "/health")["status"] == "ready", "full startup")
        require("task_validate" in tools(sock), "task support missing")
        yield sock
        if kill:
            child.kill()
        else:
            child.stdin.close()
        require(child.wait(35) == (-9 if kill else 0), "extended shutdown")


WS = dict(project_id="lab", branch="main")
BRANCH = "?project_id=lab&branch=main"
SOURCE = "data/workspace/projects/lab/main/docs/a.md"
TEXT = "проект λ"


def digest(data):
    return hashlib.sha256(data).hexdigest()


def workspace(sock):
    revisions = []
    for version in (1, 2):
        for name in "ab"[:version]:
            api(
                sock,
                "workspace/write",
                dict(WS, path=f"docs/{name}.md", text=TEXT + str(version), index=False),
            )
        rev = api(sock, "workspace/commit", dict(WS, message=str(version), author="agent:lab"))
        revisions.append(rev["commit_id"])
    api(
        sock,
        "workspace/revert",
        dict(WS, commit_id=revisions[0], expected_current_commit_id=revisions[1], reindex=False),
    )
    return revisions


def graph(sock):
    nodes = [
        dict(id=k, name=k, type="project", dataset_id="lab", properties="{}")
        for k in ("project", "old", "new")
    ]
    base = dict(
        source_id="project",
        relationship_name="owns",
        dataset_id="lab",
        confidence=0.75,
        properties='{"owner":"lab"}',
    )
    boundary = "2021-01-01T00:00:00Z"
    edges = [
        dict(
            base,
            id="first",
            target_id="old",
            valid_from="2020-01-01T00:00:00Z",
            valid_until=boundary,
            superseded_by="second",
        ),
        dict(base, id="second", target_id="new", valid_from=boundary),
    ]
    counts = api(sock, "sync/import/graph", dict(nodes=nodes, edges=edges))
    require(
        counts["nodes_imported"] == 3
        and counts["edges_imported"] == 2
        and not counts.get("nodes_failed")
        and not counts.get("edges_failed"),
        counts,
    )


def conversation():
    messages = [
        dict(external_id=f"m{i}", ordinal=i, role=role, kind="text", content=TEXT + str(i))
        for i, role in enumerate(["user", "assistant", "user", "assistant"])
    ]
    return dict(
        run_id="r",
        source_path="lab.jsonl",
        finish=True,
        conversation=dict(platform="codex", session_id="imported", title="lab", messages=messages),
    )


def turn(sock, i):
    row = api(
        sock,
        "interactions",
        dict(session_id="live", query=f"q{i}", response=TEXT + str(i), search_type="chat"),
    )
    require(row["saved"], row)
    return row["id"]


def task(sock, revision, uri, key):
    opened = call(
        sock,
        "task_open",
        collection="local",
        room="memory",
        objective=TEXT,
        idempotency_key=key,
        risk_level="low",
        definition_of_done=[dict(criterion_id="c", description="verify")],
    )
    tid = opened["task_id"]
    version = opened["version"]

    def advance(name, **args):
        nonlocal version
        result = call(sock, "task_" + name, task_id=tid, base_version=version, **args)
        version = result["version"]
        return result

    advance("plan", steps=[dict(step_id="s", description="read", criterion_ids=["c"])])
    owner = dict(step_id="s", actor_id="tester")
    advance("step", **owner, action="claim", lease_seconds=3600)
    if key == "active":
        return tid, version
    receipt = advance(
        "receipt",
        **owner,
        idempotency_key="receipt",
        receipt_type="artifact",
        criterion_ids=["c"],
        status="pass",
        observation=TEXT,
        evidence_uri=uri,
        artifact_digest=digest((TEXT + "1").encode()),
        workspace_revision=revision,
    )
    advance("step", **owner, action="pass")
    checkpoint = dict(idempotency_key="cp", summary=TEXT, workspace_revision=revision, verified=[TEXT])
    if key == "portable":
        checkpoint["memory_candidates"] = [
            dict(
                key="derived",
                value=TEXT,
                room="memory",
                hall="fact",
                evidence_receipt_ids=[receipt["receipt_id"]],
            )
        ]
    advance("checkpoint", **checkpoint)
    require(advance("checkpoint", **checkpoint)["idempotent_replay"], "checkpoint replay")
    return tid, version, receipt["receipt_id"]


def memory(sock):
    for key in ("pin", "change", "remove"):
        call(
            sock,
            "save_memory",
            key=key,
            collection="local",
            room="memory",
            hall="fact",
            value=TEXT + key,
            pin=key == "pin",
        )
    old = {m["key"]: m["id"] for m in call(sock, "list_memories", collection="local")["memories"]}
    changed = call(sock, "supersede_memory", old_memory_id=old["change"], new_value=TEXT, reason="v2")
    call(sock, "delete_memory", memory_id=old["remove"])
    return old, changed["new_memory_id"]


def snapshot(project):
    storage = project / ".levara"
    with closing(sqlite3.connect((storage / "data/levara.db").as_uri() + "?mode=rw", uri=True)) as db:
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "SQLite integrity")
        require(not db.execute("PRAGMA foreign_key_check").fetchall(), "broken foreign key")
        # Operational logs can change on each restart.
        names = db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
        tables = {}
        for (name,) in names:
            if name in ("heartbeats", "search_interactions_v2"):
                continue
            rows = db.execute('SELECT * FROM "' + name.replace('"', '""') + '"').fetchall()
            if rows:
                tables[name] = sorted(rows, key=repr)
    files = {
        str(f.relative_to(storage)): digest(f.read_bytes())
        for sub in ("projects", ".kb/commits")
        for f in (storage / "data/workspace" / sub).rglob("*")
        if f.is_file()
    }
    return tables, files


def compare(project, expected):
    restored = snapshot(project)
    for actual, ref in zip(restored, expected):
        changed = [key for key in actual.keys() | ref.keys() if actual.get(key) != ref.get(key)]
        require(not changed, ("changed contents", changed))


def check_core(sock, project, ids, revisions, turns):
    storage = project / ".levara"
    old, current = ids
    pinned = call(sock, "wake_up", collection="local", max_tokens=300)["pinned"]
    require([(m["key"], m["value"]) for m in pinned] == [("pin", TEXT + "pin")], pinned)
    visible = call(sock, "list_memories", collection="local")["memories"]
    wanted = {"change": (current, TEXT), "pin": (old["pin"], TEXT + "pin")}
    require({m["key"]: (m["id"], m["value"]) for m in visible if m["key"] != "derived"} == wanted, visible)
    with closing(sqlite3.connect((storage / "data/levara.db").as_uri() + "?mode=rw", uri=True)) as db:
        require(
            db.execute("SELECT superseded_by FROM memories WHERE id=?", (old["change"],)).fetchone()
            == (current,),
            "supersession link",
        )
        require(
            db.execute("SELECT memory_id FROM memory_sync_deletions").fetchall() == [(old["remove"],)],
            "missing tombstone",
        )
        clients = db.execute("SELECT interaction_id FROM interaction_provenance WHERE kind='client'")
        require(sorted(x[0] for x in clients) == sorted(turns), "chat provenance")
    rows = api(sock, "interactions/live")
    require(
        [(x["id"], x["query"], x["response"]) for x in rows]
        == [(uid, f"q{i}", TEXT + str(i)) for i, uid in enumerate(turns)],
        rows,
    )
    chat = api(sock, "chats/import/sessions/codex/imported")["messages"]
    expected = conversation()["conversation"]["messages"]
    require(len(chat) == len(expected) and all(x.items() <= y.items() for x, y in zip(expected, chat)), chat)
    exported = api(sock, "sync/export/graph")
    edges = {row["id"]: row for row in exported["edges"]}
    require(
        len(exported["nodes"]) == 3
        and set(edges) == {"first", "second"}
        and edges["first"]["superseded_by"] == "second"
        and edges["first"]["valid_until"] == edges["second"]["valid_from"],
        exported,
    )
    for when, visible in [(1609459199, ["old"]), (1609459200, ["old", "new"]), (1609459201, ["new"])]:
        targets = [
            k for k in ("old", "new") if api(sock, f"graph/path?from=project&to={k}&as_of={when}")["edges"]
        ]
        require(targets == visible, (when, targets))
    log = api(sock, "workspace/log" + BRANCH)["commits"]
    require([x["commit_id"] for x in log] == revisions[::-1], log)
    for i, revision in enumerate(reversed(log), 1):
        content = (TEXT + str(i)).encode()
        require(sorted(f["path"] for f in revision["files"]) == [f"docs/{k}.md" for k in "ab"[:i]], revision)
        for f in revision["files"]:
            stored = storage / revision["path"] / "files" / f["path"]
            require(
                stored.read_bytes() == content
                and digest(content) == f["digest"]
                and f["size"] == len(content),
                f,
            )
    read = api(sock, "workspace/read" + BRANCH + "&path=docs/a.md")
    require(read["text"] == TEXT + "1" and not (storage / SOURCE).with_name("b.md").exists(), read)
    lexical = call(sock, "search", collection="vectors", search_type="BM25", search_query="needle")["results"]
    require([(r["id"], json.loads(r["metadata"])["marker"]) for r in lexical] == [("native", TEXT)], lexical)
    found = api(sock, "search", dict(collection="vectors", vector=[1] + [0] * 127))["results"]
    require([(r["id"], r["metadata"]["marker"]) for r in found] == [("native", TEXT)], found)


def check_full(sock, revision, portable, absolute):
    entries = call(sock, "diary_read", agent="agent", collection="local")["entries"]
    require([(r["key"], r["value"]) for r in entries] == [("note", TEXT)], entries)
    require(not call(sock, "diary_read", agent="other", collection="local")["entries"], "diary leak")
    for moment, target in [("2020-12-31T23:59:59Z", "old"), ("2021-01-01T00:00:00Z", "new"), ("", "new")]:
        edges = call(sock, "query_entity", name="project", as_of=moment)["edges"]
        require([e["target_id"] for e in edges] == [target], edges)
    for tid, version, receipt in (portable, absolute):
        completed = tid == portable[0]
        task_state = call(sock, "task_bootstrap", task_id=tid, max_tokens=4000)
        require(
            task_state["status"] == ("completed" if completed else "running")
            and task_state["version"] == version + int(completed)
            and task_state["steps"][0]["status"] == "passed"
            and task_state["workspace_revision"] == revision
            and task_state["last_checkpoint"][0]["summary"] == TEXT,
            task_state,
        )
        check = call(sock, "task_validate", task_id=tid)
        if completed:
            require(check["valid"], check)
            replay = call(sock, "task_complete", task_id=tid, expected_version=version)
            require(replay["already_completed"] and replay["version"] == version + 1, replay)
        else:
            require(check["valid"], check)
    records = call(sock, "list_memories", collection="local")["memories"]
    derived = [m for m in records if m["key"] == "derived"]
    require(
        len(derived) == 1
        and derived[0]["source_task_id"] == portable[0]
        and derived[0]["source_receipt_ids"] == [portable[2]]
        and derived[0]["value"] == TEXT
        and derived[0]["verification_status"] == "receipt-validated",
        derived,
    )
    return check["valid"]


@contextmanager
def registry(binary, state):
    root = state.parent
    with process([binary, "personal", "serve", "-state", state], root, {"HOME": str(root)}):
        wait_for(lambda: (state / "registry.sock").is_socket())
        require(listing(state) == {}, "state is not isolated")
        yield


def prepare(state, uid):
    sock, reply = control(state, action="prepare", id=uid)
    sock.close()
    return reply["transfer"]


def refused(state, project, message, **request):
    def tree():
        return {
            p.relative_to(project): (p.stat().st_mtime_ns, digest(p.read_bytes()) if p.is_file() else "")
            for p in project.rglob("*")
        }

    before, registry_rows = tree(), listing(state)
    try:
        conn, reply = control(state, action="mcp", project=str(project), **request)
    except RuntimeError as err:
        require(message in str(err), str(err))
    else:
        conn.close()
        raise RuntimeError(("accepted unexpected transfer", reply))
    require(tree() == before and listing(state) == registry_rows, "rejected transfer changed state")


def run(binary, root):
    project, state = root / "a", root / "state"
    project.mkdir()
    report = dict(server_sha256=digest(binary.read_bytes()), phases=[])
    with registry(binary, state):
        with personal(state, project=str(project), kill=True) as sock:
            uid = next(iter(listing(state)))
            try:
                prepare(state, uid)
            except RuntimeError as err:
                require("closed" in str(err), str(err))
            else:
                raise RuntimeError("prepared an active project")
            ids = memory(sock)
            graph(sock)
            revisions = workspace(sock)
            api(
                sock,
                "insert",
                dict(collection="vectors", id="native", vector=[1] + [0] * 127, metadata={"marker": TEXT}),
            )
            require(api(sock, "chats/import", conversation())["inserted"] == 4, "chat import")
            turns = [turn(sock, i) for i in range(2)]
            core_snapshot = snapshot(project)
        # No BM25 writer in core. Seed only this closed directory in the native JSONL format.
        name = base64.urlsafe_b64encode(b"vectors").decode().rstrip("=")
        lexical = project / f".levara/data/bm25/{name}.jsonl"
        lexical.write_text(json.dumps(dict(i="native", t="needle", m=json.dumps(dict(marker=TEXT)))) + "\n")
        with personal(state, id=uid) as sock:
            check_core(sock, project, ids, revisions, turns)
        compare(project, core_snapshot)
        report["phases"].append("core_kill_reopen")
        with extended(binary, project, kill=True) as sock:
            call(sock, "diary_write", agent="agent", collection="local", key="note", value=TEXT)
            leased, version = task(sock, revisions[0], None, "active")
            absolute = task(sock, revisions[0], "file://" + str(project / ".levara" / SOURCE), "absolute")
            portable = task(sock, revisions[0], "file://" + SOURCE, "portable")
            require(call(sock, "task_validate", task_id=absolute[0])["valid"], "absolute baseline")
            done = call(sock, "task_complete", task_id=portable[0], expected_version=portable[1])
            require(done["promoted_memories"] == 1, done)
            baseline = snapshot(project)
        with personal(state, id=uid) as sock:
            check_core(sock, project, ids, revisions, turns)
        with extended(binary, project) as sock:
            check_full(sock, revisions[0], portable, absolute)
        report["phases"].append("task_kill_promotion_replay")
        compare(project, baseline)
        # Reconstruct the prior release's immutable row in this disposable fixture.
        # Its digest already covers the exact absolute request.
        with closing(sqlite3.connect(project / ".levara/data/levara.db")) as db:
            uri = db.execute("SELECT evidence_uri FROM task_receipts WHERE id=?", (absolute[2],)).fetchone()
            require(uri == ("file://" + SOURCE,), ("absolute reference was not normalized", uri))
            db.execute(
                "UPDATE task_receipts SET evidence_uri=? WHERE id=?",
                ("file://" + str(project / ".levara" / SOURCE), absolute[2]),
            )
            db.commit()
        baseline = snapshot(project)
        report["rows"] = {name: len(rows) for name, rows in baseline[0].items()}
        report["workspace_files"] = len(baseline[1])
        for stage in ("unload", "move", "crash", "crash_move", "return"):
            moved = "move" in stage or stage == "return"
            if "crash" in stage:
                with personal(state, id=uid, kill=True) as sock:
                    turns.append(turn(sock, len(turns)))
                    baseline = snapshot(project)
                wal = project / ".levara/data/levara.db-wal"
                report[stage + "_wal_bytes"] = wal.stat().st_size if wal.exists() else 0
                require(report[stage + "_wal_bytes"] > 32, "no WAL frames")
                if stage == "crash_move":
                    copy_ticket = prepare(state, uid)
                    # Preserve two offline copies before opening any database.
                    crash_baseline = baseline
                    shutil.copytree(project, root / "complete")
                    shutil.copytree(
                        project,
                        root / "incomplete",
                        ignore=shutil.ignore_patterns("levara.db-wal", "levara.db-shm"),
                    )
            if moved:
                ticket = prepare(state, uid)
                project = project.rename(root / ("a" if stage == "return" else stage))
                refused(state, project, "receipt", move=True)
                bad = dict(ticket, sha256="0" * 64)
                refused(state, project, "integrity", move=True, transfer=bad)
            req = dict(project=str(project), move=True, transfer=ticket) if moved else dict(id=uid)
            with personal(state, **req) as sock:
                check_core(sock, project, ids, revisions, turns)
            compare(project, baseline)
            with extended(binary, project) as sock:
                valid = check_full(sock, revisions[0], portable, absolute)
                if stage == "move":
                    artifact = project / ".levara" / SOURCE
                    original = artifact.read_bytes()
                    artifact.write_bytes(original[:-1] + b"0")
                    for tid in (portable[0], absolute[0]):
                        failed = call(sock, "task_validate", task_id=tid)
                        require(not failed["valid"] and failed["failed_receipts"] == ["c"], failed)
                    artifact.write_bytes(original)
                    check_full(sock, revisions[0], portable, absolute)
                    report["changed_artifact_rejected"] = True
            compare(project, baseline)
            report["phases"].append(
                dict(name=stage, absolute_receipt_valid=valid, portable_receipt_valid=True, turns=len(turns))
            )
        with extended(binary, project) as sock:
            state_before = call(sock, "task_bootstrap", task_id=leased)
            require(state_before["steps"][0]["status"] == "active", "lease lost")
            released = call(
                sock,
                "task_step",
                task_id=leased,
                base_version=version,
                step_id="s",
                actor_id="tester",
                action="release",
            )
            require(released["version"] == version + 1, released)
        with personal(state, id=uid) as sock:
            require(api(sock, "chats/import", conversation())["inserted"] == 0, "duplicate messages")
            check_core(sock, project, ids, revisions, turns)
        with closing(
            sqlite3.connect((project / ".levara/data/levara.db").as_uri() + "?mode=rw", uri=True)
        ) as db:
            report["index_jobs"] = db.execute(
                "SELECT operation,status,count(*) FROM memory_index_jobs "
                "GROUP BY operation,status ORDER BY operation,status"
            ).fetchall()
            require(report["index_jobs"] and all(row[1] == "pending" for row in report["index_jobs"]), report)
            require(
                db.execute("SELECT count(*) FROM memory_index_jobs WHERE attempts<>0 OR last_error<>''").fetchone()
                == (0,),
                "paused index consumed attempts",
            )
            report["empty_endpoint_errors"] = db.execute(
                "SELECT count(*) FROM memory_index_jobs WHERE "
                "last_error LIKE '%unsupported protocol scheme%'"
            ).fetchone()[0]
            require(
                db.execute(
                    "SELECT count(*) FROM task_memory_links l JOIN memories m ON m.id=l.memory_id "
                    "WHERE l.relation='produced' AND l.task_id=m.source_task_id AND l.task_id=?",
                    (portable[0],),
                ).fetchone()
                == (1,),
                "missing task link",
            )
        require(listing(state) == {uid: dict(path=str(project), pid=0, clients=0)}, "registry mismatch")
    fresh = root / "fresh"
    with registry(binary, fresh):
        refused(fresh, root / "complete", "receipt")
        with personal(fresh, project=str(root / "complete"), transfer=copy_ticket) as sock:
            check_core(sock, root / "complete", ids, revisions, turns)
        compare(root / "complete", crash_baseline)
        with extended(binary, root / "complete") as sock:
            report["copy_absolute_valid"] = check_full(sock, revisions[0], portable, absolute)
        compare(root / "complete", crash_baseline)
        report["copy_turns"] = len(turns)
        valid_ticket = prepare(fresh, uid)
    negative = root / "negative"
    with registry(binary, negative):
        refused(negative, root / "incomplete", "integrity", transfer=copy_ticket)
        report["without_sqlite_wal"] = dict(accepted=False, unchanged=True)
        damaged = root / "damaged"
        shutil.copytree(root / "complete", damaged)
        # Each mutation starts from the same closed, verified tree.
        refused(negative, damaged, "receipt", transfer=dict(valid_ticket, id=str(uuid.uuid4())))
        refused(negative, damaged, "integrity", transfer=dict(valid_ticket, source=str(root / "wrong")))
        file = damaged / ".levara" / SOURCE
        content = file.read_bytes()
        file.write_bytes(content[:-1] + b"0")
        refused(negative, damaged, "integrity", transfer=valid_ticket)
        file.write_bytes(content)
        alias = damaged / ".levara/alias"
        os.link(file, alias)
        refused(negative, damaged, "hard-linked", transfer=valid_ticket)
        alias.unlink()
        extra = damaged / ".levara/unexpected"
        extra.write_text("extra")
        refused(negative, damaged, "integrity", transfer=valid_ticket)
        extra.unlink()
        (damaged / ".levara/data/workspace/.kb/commits").rename(damaged / "removed")
        refused(negative, damaged, "integrity", transfer=valid_ticket)
        report["rejected"] = [
            "no_receipt",
            "wrong_digest",
            "wrong_id",
            "wrong_source",
            "hard_link",
            "missing_wal_shm",
            "changed_bytes",
            "extra_file",
            "missing_history",
        ]
    return report


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-integrity-") as tmp:
        base = Path(tmp).resolve()
        result = run(Path(sys.argv[1]).resolve(strict=True), base)
        require("DATA RACE" not in (base / "log").read_text(), "race detected")
        result["stand_sha256"] = digest(Path(__file__).read_bytes())
        print(json.dumps(result, indent=2))
