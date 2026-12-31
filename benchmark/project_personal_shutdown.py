"""Crash windows and final WAL sync failure in a disposable Go overlay build."""

from contextlib import closing
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile

from project_personal import require, rpc, save, wait_for
from project_personal_integrity import (
    api,
    call,
    control,
    digest,
    listing,
    personal,
    refused,
    registry,
)


def build(root):
    # The marker is private to this build. No switches in the shipped server.
    replace = {}
    marker = json.dumps(str(root / "fault"))

    def overlay(path, edits):
        original = Path(path).resolve()
        source = original.read_text()
        for old, new in edits:
            require(source.count(old) == 1, old)
            source = source.replace(old, new)
        temp = root / original.name
        temp.write_text(source)
        replace[str(original)] = str(temp)

    def kill(phase):
        return f'if v,_:=os.ReadFile({marker}); string(v)=="{phase}" {{ p,_:=os.FindProcess(os.Getpid()); _=p.Kill(); select{{}} }}\n'

    rename = "if err := renameNewPersonalProject("
    sync = "return syncPersonalDir(root)"
    pause = f'if v,_:=os.ReadFile({marker}); string(v)=="pause" {{ for i:=0;i<500;i++ {{ if _,err:=os.Stat({marker}); err!=nil {{break}}; time.Sleep(10*time.Millisecond) }} }}\n'
    overlay(
        "cmd/server/personal_registry.go",
        [(rename, kill("before") + rename), (sync, kill("after") + pause + sync)],
    )
    close = "if err := w.file.Sync(); err != nil {\n\t\t_ = w.file.Close()"
    overlay(
        "internal/store/wal.go",
        [
            (
                close,
                f'if v,_:=os.ReadFile({marker}); string(v)=="full" {{ _=w.file.Close(); return syscall.ENOSPC }}\n'
                + close,
            )
        ],
    )
    commit = "err = tx.Commit()"
    overlay(
        "pkg/mcp/tool_save_recall_memory.go",
        [
            ('"context"', '"context"\n"os"\n"syscall"'),
            (
                commit,
                f'if v,_:=os.ReadFile({marker}); string(v)=="term" {{ p,_:=os.FindProcess(os.Getpid()); _=p.Signal(syscall.SIGTERM); time.Sleep(80*time.Millisecond) }}\n'
                + f'if v,_:=os.ReadFile({marker}); string(v)=="detach" {{ _=os.WriteFile({marker}, []byte("saving"), 0600); for i:=0;i<500;i++ {{ if _,err:=os.Stat({marker}); err!=nil {{break}}; time.Sleep(10*time.Millisecond) }} }}\n'
                + commit,
            ),
        ],
    )
    config = root / "overlay.json"
    config.write_text(json.dumps({"Replace": replace}))
    binary = root / "fault-server"
    subprocess.run(
        ["go", "build", "-overlay", config, "-o", binary, "./cmd/server"], check=True
    )
    return binary


def verify(binary, root):
    state = root / "state"
    project = root / "project ?#%"
    project.mkdir()
    storage = project / ".levara"
    fault = root / "fault"
    # Keep the original cwd alive while replacing the published pathname.
    other = root / "race"
    other.mkdir()
    target = other / ".levara"
    fault.write_text("pause")
    with registry(binary, state), ThreadPoolExecutor(1) as pool:
        future = pool.submit(control, state, action="mcp", project=str(other))
        wait_for(target.is_dir)
        target.rename(other / "old")
        shutil.copytree(other / "old", target)
        fault.unlink()
        try:
            conn, _ = future.result()
        except RuntimeError as err:
            require("changed during startup" in str(err), err)
        else:
            conn.close()
            raise RuntimeError("registered a copy over a live worker")
        require(not listing(state), "bound swapped directory")
    state = root / "recovery"
    for phase in ("before", "after"):
        fault.write_text(phase)
        with registry(binary, state):
            try:
                conn, reply = control(state, action="mcp", project=str(project))
            except RuntimeError as err:
                require("signal: killed" in str(err), err)
            else:
                conn.close()
                raise RuntimeError(reply)
            require(not listing(state), "bound before ready")
            require(storage.exists() == (phase == "after"), phase)
            require(not list(project.glob(".levara-init-*")), "staging retained")

    uid = json.loads((storage / "project.json").read_text())["id"]
    fault.unlink()
    vector = [1] + [0] * 127
    with registry(binary, state):
        original = project / "original"
        storage.rename(original)
        shutil.copytree(original, storage)
        refused(state, project, "transfer receipt")
        shutil.rmtree(storage)
        original.rename(storage)
        with personal(state, project=str(project)) as sock:
            require(list(listing(state)) == [uid], "new identity after crash")
            api(
                sock,
                "insert",
                dict(
                    collection="vectors",
                    id="acked",
                    vector=vector,
                    metadata={"marker": "v1"},
                ),
            )
        require(not list(state.glob("*.creating-*")), "creation record retained")
        with subprocess.Popen(
            [binary, "personal", "mcp", "-state", state, "-id", uid],
            env={"HOME": str(root)},
            cwd=root,
            text=True,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        ) as client:
            rpc(
                client,
                "initialize",
                protocolVersion="2025-03-26",
                capabilities={},
                clientInfo=dict(name="fault", version="1"),
            )
            save(client, "one")
            save(client, "two")
            fault.write_text("full")
            client.stdin.close()
            require(
                client.wait(40) != 0 and "exit status" in client.stderr.read(),
                "false success",
            )
        require("no space left on device" in (root / "log").read_text(), "missed fault")
        fault.unlink()
        require(listing(state)[uid]["pid"] == 0, "writer retained")
        with personal(state, id=uid) as sock:
            rows = api(sock, "search", dict(collection="vectors", vector=vector))[
                "results"
            ]
            require(
                [(x["id"], x["metadata"]["marker"]) for x in rows] == [("acked", "v1")],
                rows,
            )
        # Last-client detach during a write must stop accepting new requests
        # while allowing the active transaction to commit and send its reply.
        conn, opened = control(state, action="mcp", id=uid)
        with conn, conn.makefile("rb") as stream, ThreadPoolExecutor(1) as pool:
            fault.write_text("detach")
            sock = Path(opened["socket"])
            write = pool.submit(
                call, str(sock), "save_memory", collection="local", key="same",
                value="drained", room="memory", hall="fact",
            )
            wait_for(lambda: fault.read_text() == "saving" or write.done())
            require(not write.done(), "missed active transaction")
            conn.sendall(b"x")
            wait_for(lambda: not sock.exists() or write.done())
            require(not write.done(), "listener still open at commit")
            fault.unlink()
            require(write.result()["index_status"] == "pending", "lost queued write")
            conn.settimeout(35)
            require(not json.loads(stream.readline()).get("error"), "detach failed")
        # Deliver SIGTERM inside the transaction, after enqueue, before COMMIT.
        conn, opened = control(state, action="mcp", id=uid)
        with conn, conn.makefile("rb") as stream:
            fault.write_text("term")
            saved = call(
                opened["socket"],
                "save_memory",
                collection="local",
                key="late",
                value="accepted",
                room="memory",
                hall="fact",
            )
            require(saved["index_status"] == "pending", saved)
            conn.settimeout(35)
            require(
                not json.loads(stream.readline()).get("error"), "worker did not drain"
            )
            fault.unlink()
        with personal(state, id=uid) as sock:
            visible = call(sock, "list_memories", collection="local")["memories"]
            require(
                {r["key"]: r["value"] for r in visible}
                == {"same": "drained", "late": "accepted"},
                visible,
            )
    # SIGTERM at the registry must also reflect a failed worker shutdown.
    with (
        (root / "log").open("a") as log,
        subprocess.Popen(
            [binary, "personal", "serve", "-state", state],
            env={"HOME": str(root)},
            cwd=root,
            stderr=log,
        ) as supervisor,
    ):
        try:
            wait_for(lambda: (state / "registry.sock").is_socket())
            conn, _ = control(state, action="mcp", id=uid)
            with conn:
                fault.write_text("full")
                supervisor.terminate()
                require(supervisor.wait(40) == 1, "registry hid WAL failure")
        finally:
            if supervisor.poll() is None:
                supervisor.kill()
    with closing(
        sqlite3.connect((storage / "data/levara.db").as_uri() + "?mode=rw", uri=True)
    ) as db:
        require(
            db.execute("pragma integrity_check").fetchall() == [("ok",)],
            "SQL corruption",
        )
        require(
            db.execute("select value from memories order by key").fetchall()
            == [("accepted",), ("drained",)],
            "lost update",
        )
        pending = db.execute(
            "select digest from memory_index_jobs where status='pending'"
        ).fetchall()
        require((digest(b"same\0drained"),) in pending, ("missing current job", pending))
        require((digest(b"late\0accepted"),) in pending, "missing job after SIGTERM")
    return dict(
        binary=digest(binary.read_bytes()),
        detach_before_commit=True,
        sigterm_before_commit=True,
        killed=["before_rename", "after_rename"],
        rejected_copy=True,
        live_swap_rejected=True,
        same_uuid=True,
        wal_enospc_nonzero=True,
        native_recovered=True,
        latest_memory=True,
        pending=len(pending),
        current_job=True,
        registry_enospc_nonzero=True,
        integrity_check="ok",
    )


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(dir=Path(sys.argv[1]).resolve()) as tmp:
        root = Path(tmp)
        print(json.dumps(verify(build(root), root), indent=2))
