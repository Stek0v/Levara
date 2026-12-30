"""Trace idle Personal SQLite execution in a disposable build, separately from timings."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from http.server import ThreadingHTTPServer
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
from threading import Event, Thread
import time

from project_personal_index import Encoder
from project_personal_integrity import (
    call,
    digest,
    listing,
    personal,
    process,
    require,
    wait_for,
)


TRACE = """
        if err := c.Trace(sqlite3.TRACE_STMT, func(_ sqlite3.TraceEvent, _, stmt any) error {
            sql := strings.ToLower(stmt.(string))
            kind := "other"
            switch {
            case strings.Contains(sql, "memory_index_jobs"):
                kind = "jobs"
            case strings.Contains(sql, "select count(*) from memories"):
                kind = "memory_count"
            }
            log.Print("PERSONAL_TRACE ", kind)
            return nil
        }); err != nil {
            return err
        }
"""


def build(opts, tmp):
    # Overlay the saved packages, including files added or removed since capture.
    files = {}
    if opts.baseline:
        for folder in (
            "cmd/server",
            "internal/http",
            "internal/grpc",
            "pkg/memoryindex",
            "pkg/bm25",
        ):
            current = Path(folder).resolve()
            original = opts.baseline.resolve() / folder
            require(original.is_dir(), original)
            for path in [*current.glob("*.go"), *original.glob("*.go")]:
                old = original / path.name
                files[str(current / path.name)] = str(old) if old.exists() else ""

    def patch(path, changes):
        name = str(Path(path).resolve())
        s = Path(files.get(name, name)).read_text()
        for before, after in changes:
            require(s.count(before) == 1, (name, before))
            s = s.replace(before, after)
        target = tmp / Path(name).name
        target.write_text(s)
        files[name] = str(target)

    patch(
        "cmd/server/personal_checkpoint.go",
        [
            ('"log"', '"log"\n"strings"'),
            ("c.WALHook(", TRACE + "c.WALHook("),
        ],
    )
    if opts.tick:
        patch(
            "internal/http/mcp_session.go",
            [
                (
                    "time.NewTicker(5 * time.Minute)",
                    f"time.NewTicker({opts.tick} * time.Second)",
                ),
            ],
        )
    overlay = tmp / "overlay.json"
    overlay.write_text(json.dumps({"Replace": files}))
    subprocess.run(
        ["go", "build", "-overlay", overlay, "-o", opts.binary, "./cmd/server"],
        check=True,
    )


def trace(log, offset):
    with log.open("rb") as stream:
        stream.seek(offset)
        return Counter(
            line.rsplit(b"PERSONAL_TRACE ", 1)[1].strip().decode()
            for line in stream
            if b"PERSONAL_TRACE " in line
        )


def observe(opts, root, provider=None):
    state, project, log = root / "state", root / "project", root / "log"
    project.mkdir(parents=True)
    args = [opts.binary.resolve(), "personal", "serve", "-state", state]
    if provider:
        args += [
            "-embed-endpoint",
            f"http://127.0.0.1:{provider.server_port}/v1/embeddings",
            "-embed-model",
            "lab-128",
        ]

    def save(sock, key):
        call(
            sock,
            "save_memory",
            key=key,
            collection="probe",
            room="memory",
            hall="fact",
            value="sample",
        )
        with closing(
            sqlite3.connect(
                (project / ".levara/data/levara.db").as_uri() + "?mode=ro", uri=True
            )
        ) as db:
            job = "SELECT status FROM memory_index_jobs WHERE memory_id=(SELECT id FROM memories WHERE key=?)"
            wait_for(
                lambda: db.execute(job, (key,)).fetchone()
                == ("completed" if provider else "pending",)
            )

    with process(args, root, {"HOME": str(root)}):
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, project=str(project)) as sock:
            save(sock, "first")
            (worker,) = listing(state).values()
            time.sleep(3)
            offset = log.stat().st_size
            calls = len(provider.calls) if provider else 0
            start = time.monotonic()
            time.sleep(opts.seconds)
            idle = trace(log, offset)
            elapsed = time.monotonic() - start
            require(not provider or len(provider.calls) == calls, "idle embedding")
            require((worker,) == tuple(listing(state).values()), "worker replaced")
            # Positive control on the same live worker, after the idle window.
            control = log.stat().st_size
            save(sock, "second")
            require(trace(log, control)["jobs"] > 0, "missing SQLite trace")
            require(
                not provider or calls > 0 and len(provider.calls) > calls,
                "encoder did not resume",
            )
            return dict(
                seconds=round(elapsed, 3),
                statements=sum(idle.values()),
                kinds=idle,
                jobs_after_wake="completed" if provider else "pending",
            )


def run(opts, root):
    with (
        ThreadingHTTPServer(("127.0.0.1", 0), Encoder) as provider,
        ThreadPoolExecutor(2) as pool,
    ):
        provider.calls = []
        provider.release = Event()
        provider.release.set()
        Thread(target=provider.serve_forever, daemon=True).start()
        try:
            paused = pool.submit(observe, opts, root / "off")
            enabled = pool.submit(observe, opts, root / "on", provider)
            return dict(
                sha256=digest(opts.binary.read_bytes()),
                disabled=paused.result(),
                enabled=enabled.result(),
            )
        finally:
            provider.shutdown()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(required=True)
    compile_cmd = commands.add_parser("build")
    compile_cmd.add_argument("binary", type=Path)
    compile_cmd.add_argument("--baseline", type=Path, help="saved Go package tree")
    compile_cmd.add_argument(
        "--tick",
        type=int,
        default=5,
        help="session timer in seconds, 0 keeps production timing",
    )
    probe = commands.add_parser("run")
    probe.add_argument("binary", type=Path)
    probe.add_argument("work", type=Path)
    probe.add_argument("--seconds", type=int, default=12)
    opts = parser.parse_args()
    if hasattr(opts, "tick"):
        require(opts.tick >= 0 and not opts.binary.exists(), "use a fresh output path")
        with tempfile.TemporaryDirectory() as tmp:
            build(opts, Path(tmp))
    else:
        require(
            opts.seconds > 0 and opts.binary.is_file() and opts.work.is_dir(),
            "invalid inputs",
        )
        with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
            print(json.dumps(run(opts, Path(tmp)), indent=2))
