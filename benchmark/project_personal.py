#!/usr/bin/env python3
"""Exercise Personal C with private roots and real stdio clients on macOS."""
import concurrent.futures
import contextlib
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import select
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
from threading import Timer
import time
import uuid

from project_idle import usage


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def wait_for(check):
    end = time.monotonic() + 40
    while not check():
        require(time.monotonic() < end, "timeout: " + repr(check))
        time.sleep(.02)


def alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False


def rpc(client, method, **params):
    line = dict(jsonrpc="2.0", id=1, method=method, params=params)
    client.stdin.write(json.dumps(line) + "\n")
    client.stdin.flush()
    require(select.select([client.stdout], [], [], 90)[0], "no MCP response")
    line = client.stdout.readline()
    require(line, "MCP closed before reply to " + method)
    reply = json.loads(line)
    require("result" in reply and not reply["result"].get("isError"), reply)
    return reply["result"]


def pins(client, expected):
    result = rpc(client, "tools/call", name="wake_up", arguments=dict(collection="local", max_tokens=300))
    values = [p["value"] for p in result["structuredContent"]["pinned"] or []]
    require(values == expected, values)


def save(client, value):
    rpc(client, "tools/call", name="save_memory", arguments=dict(
        key="same", value=value, collection="local", room="memory", hall="fact", pin=True))
    pins(client, [value])


def stop(client):
    # POSIX wait(timeout) polls in steps up to 50 ms on Python 3.13.
    watchdog = Timer(40, client.kill)
    watchdog.start()
    try:
        client.stdin.close()
        require(client.wait() == 0, "client did not close cleanly")
    finally:
        watchdog.cancel()
    client.stdout.close()


def elapsed(start):
    return round(1000 * (time.monotonic() - start), 2)


def cold_projects(seed, folder):
    # Full SQLite schema and distinct identities, no hard-linked store files.
    for i in range(1000):
        uid = str(uuid.uuid4())
        target = folder / f"offline-{i}"
        if i > 1:
            shutil.copytree(seed, target)
            storage = target / ".levara"
            (storage / "project.json").write_text(json.dumps(dict(id=uid, version=1)))
            with contextlib.closing(sqlite3.connect(storage / "data/levara.db")) as db:
                db.execute("UPDATE personal_project SET id=?", (uid,))
                db.commit()
        elif i == 0:
            bad = target / ".levara"
            bad.mkdir(parents=True, mode=0o700)
            (bad / "project.json").write_text("broken")
        yield uid, str(target)


def scenario(binary, root, entries):
    cold = len(entries)
    state = root / "state"
    state.mkdir(mode=0o700)
    registry = state / "registry.json"
    registry.write_text(json.dumps(entries))
    a, b = root / "a ?#%", root / "b"
    a.mkdir()
    b.mkdir()
    env = dict(PATH=os.environ["PATH"], HOME=str(root), DB_PATH=str(root / "forbidden.db"),
               LEVARA_PPROF_ADDR="invalid", LEVARA_MCP_TOOLSET="full")
    log = (root / "log").open("w")
    cmd = [binary, "personal"]

    def start(action, *args):
        return subprocess.Popen([*cmd, action, "-state", state, *args], env=env, cwd=root,
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, text=True)

    def control(action, **request):
        sock = socket.socket(socket.AF_UNIX)
        sock.settimeout(90)
        sock.connect(str(state / "registry.sock"))
        sock.sendall(json.dumps(dict(action=action, **request)).encode() + b"\n")
        with sock.makefile("rb") as reader:
            return sock, json.loads(reader.readline())

    def listing():
        sock, result = control("list")
        sock.close()
        return result

    def direct(project, write=False):
        lease, reply = control("mcp", id=project)
        http = HTTPConnection("localhost", timeout=15)
        http.sock = socket.socket(socket.AF_UNIX)
        http.sock.settimeout(15)
        http.sock.connect(reply["socket"])
        args = dict(collection="vectors", vector=[1] + [0]*127)
        if write:
            args.update(id="native", metadata={"marker": "red"})
        path = "/api/v1/" + ("insert" if write else "search")
        http.request("POST", path, json.dumps(args), {"Content-Type": "application/json"})
        response = http.getresponse()
        value = json.loads(response.read())
        http.close()
        lease.sendall(b"x")
        with lease.makefile('rb') as reply_stream:
            require(json.loads(reply_stream.readline()) == {}, 'native lease not released')
        lease.close()
        require(response.status == 200, value)
        if not write:
            rows = value["results"]
            require(len(rows) == 1 and rows[0]["id"] == "native" and
                    rows[0]["metadata"]["marker"] == "red", rows)

    def refuse(**req):
        sock, result = control("mcp", **req)
        sock.close()
        require(result.get("error"), result)

    def attach(*args):
        p = start("mcp", *args)
        result = rpc(p, "initialize", protocolVersion="2025-03-26", capabilities={},
                     clientInfo=dict(name="lab", version="1"))
        require(result["toolset"]["name"] == "core", result)
        return p

    t = time.monotonic()
    server = start("serve")
    try:
        wait_for(lambda: (state / "registry.sock").is_socket())
        require(len(listing()) == cold, "registry count")
        stats = dict(cold=cold, boot_list_ms=elapsed(t))
        begin = usage(server.pid)
        time.sleep(2)
        end = usage(server.pid)
        stats.update(idle_cpu_ms=round((end["cpu_s"]-begin["cpu_s"])*1000, 3),
                     registry_rss_mib=round(end["rss"]/2**20, 2))
        t = time.monotonic()
        first = attach("-project", a)
        pins(first, [])
        stats["new_ms"] = elapsed(t)
        store = a / ".levara"
        aid = json.loads((store / "project.json").read_text())["id"]
        pid = listing()[aid]["pid"]
        require(pid > 0 and alive(pid), "no worker")
        stats["bridge_rss_mib"] = round(usage(first.pid)["rss"]/2**20, 2)
        stats["worker_rss_mib"] = round(usage(pid)["rss"]/2**20, 2)
        save(first, "red")
        t = time.monotonic()
        stop(first)
        require(not alive(pid), "worker survived final client")
        stats["close_ms"] = elapsed(t)
        t = time.monotonic()
        first = attach("-id", aid)
        pins(first, ["red"])
        stats["reopen_ms"] = elapsed(t)
        stop(first)
        stats["released_rss_mib"] = round(usage(server.pid)["rss"]/2**20, 2)
        if cold == 1000:
            # Immediate release can race the first Accept during startup.
            for _ in range(32):
                sock, reply = control("mcp", id=aid)
                require(reply.get("socket"), reply)
                sock.sendall(b"x")
                with sock.makefile("rb") as reader:
                    require(json.loads(reader.readline()) == {}, "immediate shutdown failed")
                sock.close()
                require(listing()[aid]["pid"] == 0, "worker not reaped")
            with concurrent.futures.ThreadPoolExecutor(4) as pool:
                clients = list(pool.map(lambda _: attach("-project", a), range(4)))
            row = listing()[aid]
            pid = row["pid"]
            require(row["clients"] == 4, row)
            for client in clients[:-1]:
                pins(client, ["red"])
                stop(client)
            require(alive(pid) and listing()[aid]["clients"] == 1, "premature unload")
            other = attach("-project", b)
            pins(other, [])
            save(other, "blue")
            pins(clients[-1], ["red"])
            bid = json.loads((b / ".levara/project.json").read_text())["id"]
            peer = listing()[bid]["pid"]
            require(peer != pid and alive(peer), "projects share a child")
            # While a worker is alive, replacing the root must not silently
            # hand its old context to a client opening a different folder.
            a.rename(root / "held")
            a.mkdir()
            refuse(project=str(a))
            a.rmdir()
            (root / "held").rename(a)
            direct(aid, write=True)
            os.kill(pid, signal.SIGKILL)
            require(clients[-1].wait(15) != 0, "stale session survived worker crash")
            pins(other, ["blue"])
            stop(other)
            require(not alive(peer), "second project stayed open")
            recovered = attach("-id", aid)
            pins(recovered, ["red"])
            direct(aid)
            stop(recovered)
            # Refuse duplicate IDs before even opening the copy for recovery.
            copy = root / "duplicate"
            shutil.copytree(a, copy)
            before = {p: p.stat().st_mtime_ns for p in copy.rglob("*")}
            refuse(project=str(copy))
            refuse(project=str(copy), move=True)
            require(before == {p: p.stat().st_mtime_ns for p in copy.rglob("*")}, "copy written")
            ticket = root / "transfer.json"
            prepared = start("prepare", "-id", aid)
            data, _ = prepared.communicate(timeout=60)
            require(prepared.returncode == 0 and json.loads(data)["id"] == aid, "transfer preparation")
            ticket.write_text(data)
            refuse(project=str(copy), move=True, transfer=json.loads(data))
            moved = root / "moved"
            a.rename(moved)
            refuse(id=aid)
            refuse(project=str(moved))
            refuse(project=str(moved), move=True)
            active = attach("-project", moved, "-move", "-transfer", ticket)
            pins(active, ["red"])
            direct(aid)
            stop(active)
            store = moved / ".levara"
            db = store / "data/levara.db"
            db.rename(store / "saved")
            refuse(id=aid)
            require(not db.exists(), "missing database recreated")
            shutil.copyfile(b / ".levara/data/levara.db", db)
            refuse(id=aid)
            (store / "saved").replace(db)
            store.rename(root / "aside")
            refuse(id=aid)
            require(not store.exists(), "missing storage recreated")
            store.symlink_to(root / "aside")
            refuse(id=aid)
            store.unlink()
            (root / "aside").rename(store)
            refuse(id=next(iter(entries)))
            refuse(id=list(entries)[1])
            require(not Path(list(entries.values())[1]).exists(), "offline volume created")
            active = attach("-id", aid)
            pins(active, ["red"])
            active.kill()
            active.wait(10)
            wait_for(lambda: listing()[aid]["pid"] == 0)

            # A dead registry must not leave the SQLite writer running.
            active = attach("-id", aid)
            pid = listing()[aid]["pid"]
            server.kill()
            server.wait(10)
            require(active.wait(15) != 0, "orphan client")
            wait_for(lambda: not alive(pid))
            server = start("serve")
            def restarted():
                try:
                    return listing()[aid]["pid"] == 0
                except (ConnectionRefusedError, FileNotFoundError):
                    return False
            wait_for(restarted)
            active = attach("-id", aid)
            pins(active, ["red"])
            direct(aid)
            stop(active)
        require(all(not x["pid"] and not x["clients"] for x in listing().values()), "leaked slot")
        require(not (root / "forbidden.db").exists(), "inherited database path")
        require(json.loads(registry.read_text()) == {**entries, **{
            json.loads(f.read_text())["id"]: str(f.parent.parent)
            for f in (root / "b/.levara/project.json", a / ".levara/project.json",
                      root / "moved/.levara/project.json") if f.exists()}}, "registry content")
        files = subprocess.check_output(["lsof", "-nP", "-p", str(server.pid), "-Fn"], text=True)
        require("/.levara/" not in files and "/offline-" not in files, "retained project file")
        return stats
    finally:
        server.terminate()
        server.wait(60)
        log.close()
        require(b"DATA RACE" not in (root / "log").read_bytes(), "race detector report")
        if sys.exc_info()[0]:
            print((root / "log").read_text()[-1600:], file=sys.stderr)


if __name__ == "__main__":
    binary = Path(sys.argv[1]).resolve(strict=True)
    require(shutil.which("lsof"), "lsof unavailable")
    print(hashlib.sha256(binary.read_bytes()).hexdigest())
    require(shutil.disk_usage("/tmp").free > 2 * 2**30, "need 2 GiB free")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-c-") as tmp:
        base = Path(tmp).resolve()
        seed = base / "seed"
        seed.mkdir()
        print(json.dumps(scenario(binary, seed, {})), flush=True)
        roots = list(cold_projects(seed / "a ?#%", base))
        def stamps():
            return {p: p.stat().st_mtime_ns for p in base.glob("offline-*/.levara/**/*")}

        before = stamps()
        for count in (1, 100, 1000):
            work = base / str(count)
            work.mkdir()
            entries = dict(roots if count == 1000 else roots[2:2+count])
            print(json.dumps(scenario(binary, work, entries)), flush=True)
        require(stamps() == before, "cold project files changed")
