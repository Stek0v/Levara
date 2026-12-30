"""Personal architecture audit. Run from the checkout with a matching cmd/server build."""

import argparse
from contextlib import closing
from hashlib import sha256
import json
from pathlib import Path
import shutil
import sqlite3
import subprocess
import tempfile
import time

from project_idle import usage
from project_personal_integrity import (
    call,
    control,
    listing,
    personal,
    process,
    require,
    tools,
    wait_for,
)


def graph():
    def go(*args):
        return subprocess.check_output(["go", *args], text=True).splitlines()

    (module,) = go("list", "-m", "-f", "{{.Path}}")
    prefix = module + "/"
    fmt = '{{.ImportPath}}|{{.Standard}}|{{if .Module}}{{.Module.Path}}{{end}}|{{join .Imports ","}}'
    lines = go("list", "-deps", "-f", fmt, "./cmd/server")
    local, external, standard = {}, set(), 0
    for line in lines:
        path, std, mod, imports = line.split("|")
        if mod == module:
            local[path.removeprefix(prefix)] = sorted(
                p.removeprefix(prefix)
                for p in imports.split(",")
                if p.startswith(prefix)
            )
        elif std == "true":
            standard += 1
        else:
            external.add(mod)
    packages = {
        p.removeprefix(prefix) for p in go("list", "./...") if "/node_modules/" not in p
    }
    return dict(
        toolchain=go("version")[0],
        packages=len(lines),
        standard=standard,
        modules=sorted(external),
        local=local,
        outside=sorted(packages - local.keys()),
    )


def sample(pids, root, seconds):
    def inspect(pid):
        listing = subprocess.check_output(
            ["lsof", "-nP", "-p", str(pid), "-Ftn"], text=True
        ).splitlines()
        return dict(
            inet=sum(line in ("tIPv4", "tIPv6") for line in listing),
            files=sorted(
                {
                    line[len(str(root)) + 2 :]
                    for line in listing
                    if line.startswith("n" + str(root) + "/")
                }
            ),
        )

    time.sleep(1)
    result = {k: inspect(pid) for k, pid in pids.items()}
    start = {k: usage(pid) for k, pid in pids.items()}
    t = time.monotonic()
    time.sleep(seconds)
    end = {k: usage(pid) for k, pid in pids.items()}
    elapsed = time.monotonic() - t
    for key in pids:
        result[key].update(
            cpu_pct=round(100 * (end[key]["cpu_s"] - start[key]["cpu_s"]) / elapsed, 4),
            rss_mib=round(end[key]["rss"] / 2**20, 2),
            written_bytes=end[key]["written"] - start[key]["written"],
        )
    return dict(seconds=round(elapsed, 3), processes=result)


def audit(binary, root, seconds):
    state = root / "state"
    a, b = root / "a", root / "b"
    a.mkdir()
    b.mkdir()
    result = {}
    with process(
        [binary, "personal", "serve", "-state", state], root, {"HOME": str(root)}
    ) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        require(listing(state) == {}, "nonempty registry")
        pids = {"registry": registry.pid}
        result["empty"] = sample(pids, root, seconds)
        with personal(state, project=str(a)) as sock:
            (uid,) = listing(state)
            pids["a"] = listing(state)[uid]["pid"]
            result["core"] = sorted(tools(sock))
            conn, opened = control(state, action="mcp", id=uid)
            with conn, conn.makefile("rb") as stream:
                require(opened["socket"] == sock, "second worker")
                conn.sendall(b"x")
                require(not json.loads(stream.readline()).get("error"), "detach failed")
            require(listing(state)[uid]["pid"] == pids["a"], "worker replaced")
            result["one"] = sample(pids, root, seconds)
            call(
                sock,
                "save_memory",
                collection="audit",
                key="probe",
                value="isolated sample",
                room="memory",
                hall="fact",
            )
            with personal(state, project=str(b)) as other:
                require(
                    not call(other, "list_memories", collection="audit")["memories"],
                    "cross-project result",
                )
                (pids["b"],) = [v["pid"] for k, v in listing(state).items() if k != uid]
                require(pids["a"] != pids["b"], "shared worker")
                result["two"] = sample(pids, root, seconds)
        require(
            len(listing(state)) == 2
            and all(r["pid"] == 0 for r in listing(state).values()),
            "worker retained",
        )
        result["closed"] = sample({"registry": registry.pid}, root, seconds)
    for project in (a, b):
        data = project / ".levara/data"
        files = sorted(str(p.relative_to(data)) for p in data.rglob("*") if p.is_file())
        with closing(
            sqlite3.connect((data / "levara.db").as_uri() + "?mode=rw", uri=True)
        ) as db:
            require(
                db.execute("pragma quick_check").fetchone() == ("ok",), "unhealthy SQL"
            )
            result[project.name] = dict(
                tables=[
                    x[0]
                    for x in db.execute(
                        "select name from sqlite_schema where type='table' and name not like 'sqlite_%' order by name"
                    )
                ],
                jobs=dict(
                    db.execute(
                        "select status,count(*) from memory_index_jobs group by status"
                    )
                ),
                memories=db.execute("select count(*) from memories").fetchone()[0],
                files=files,
            )
    require(
        result["a"]["memories"] == 1 and not result["b"]["memories"], "memory counts"
    )
    require(result["a"]["jobs"] == {"pending": 1} and not result["b"]["jobs"], "queue")
    for phase in ("empty", "one", "two", "closed"):
        for role, info in result[phase]["processes"].items():
            require(info["inet"] == 0, "unexpected IP socket")
            for path in info["files"]:
                if path.startswith(("a/", "b/")):
                    require(path.startswith(role + "/"), "foreign project open")
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path)
    parser.add_argument("work", type=Path)
    parser.add_argument("--seconds", type=int, default=65)
    opts = parser.parse_args()
    binary = opts.binary.resolve()
    require(
        opts.seconds > 0 and binary.is_file() and shutil.which("lsof"),
        "check inputs and lsof",
    )
    report = dict(
        graph=graph(),
        binary_sha256=sha256(binary.read_bytes()).hexdigest(),
        bytes=binary.stat().st_size,
    )
    with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
        report["runtime"] = audit(binary, Path(tmp), opts.seconds)
    print(json.dumps(report, indent=2, sort_keys=True))
