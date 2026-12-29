"""Warm Personal CPU: idle, then one real save and one semantic read per second."""

from contextlib import closing
import hashlib
import json
from pathlib import Path
import sqlite3
import sys
import tempfile
from time import perf_counter, sleep

from project_idle import usage
from project_personal_integrity import (
    call,
    listing,
    personal,
    process,
    require,
    wait_for,
)
from project_personal_lazy import latency
from project_personal_semantic import CASES, FULL, SHA, encoder, metrics, rank


def run(root, binary, model):
    project, state = root / "project", root / "state"
    project.mkdir()
    args = [
        binary,
        "personal",
        "serve",
        "-state",
        state,
        "-embed-model",
        FULL,
        "-embed-endpoint",
        f"http://127.0.0.1:{model.server_port}/v1/embeddings",
    ]
    with process(args, root, {"HOME": str(root)}) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with personal(state, project=str(project)) as sock:
            worker = next(iter(listing(state).values()))["pid"]
            pids = dict(worker=worker, model=model.pid, registry=registry.pid)

            def sample():
                return {name: usage(pid) for name, pid in pids.items()}

            def measure(start, initial):
                end = sample()
                return dict(
                    elapsed_s=round(perf_counter() - start, 3),
                    cpu_s={
                        k: round(end[k]["cpu_s"] - initial[k]["cpu_s"], 4) for k in pids
                    },
                    rss_mib={k: round(end[k]["rss"] / 2**20, 2) for k in pids},
                )

            def drained(n):
                path = (project / ".levara/data/levara.db").as_uri() + "?mode=ro"
                with closing(sqlite3.connect(path, uri=True)) as db:
                    wait_for(
                        lambda: db.execute(
                            "SELECT count(*) FROM memory_index_jobs WHERE status='completed' AND attempts=1"
                        ).fetchone()[0]
                        == n
                    )

            def save(col, i, value):
                call(
                    sock,
                    "save_memory",
                    collection=col,
                    key=f"m{i:02}",
                    value=value,
                    room="memory",
                    hall="fact",
                )

            for i, (doc, _) in enumerate(CASES):
                save("local", i, doc)
            drained(len(CASES))
            start, initial = perf_counter(), sample()
            sleep(30)
            idle = measure(start, initial)
            require(len(model.calls) == len(CASES), "unexpected idle inference")
            reads, writes, ranks = [], [], []
            start, initial = perf_counter(), sample()
            for i, (doc, query) in enumerate(CASES):
                sleep(max(0, start + i - perf_counter()))
                t = perf_counter()
                save("other", i, doc + " обновлено")
                writes.append((perf_counter() - t) * 1000)
                t = perf_counter()
                hits = call(sock, "recall_memory", collection="local", query=query)[
                    "results"
                ]
                reads.append((perf_counter() - t) * 1000)
                require(
                    hits
                    and all(h["value"] == CASES[int(h["key"][1:])][0] for h in hits),
                    "stale hit",
                )
                ranks.append(rank([h["key"] for h in hits], f"m{i:02}"))
            sleep(max(0, start + len(CASES) - perf_counter()))
            drained(2 * len(CASES))
            load = measure(start, initial)
            require(len(model.calls) == 3 * len(CASES), "missing live calls")
            return dict(
                idle=idle,
                load=load,
                read=latency(reads),
                write=latency(writes),
                quality=metrics(ranks),
            )


if __name__ == "__main__":
    binary, weights, work = map(Path.resolve, map(Path, sys.argv[1:4]))
    with weights.open("rb") as f:
        require(hashlib.file_digest(f, "sha256").hexdigest() == SHA, "unexpected GGUF")
    with (
        tempfile.TemporaryDirectory(dir=work) as tmp,
        encoder(Path(tmp), weights, "gemma") as model,
    ):
        data = run(Path(tmp), binary, model)
    data.update(
        gguf_sha256=SHA,
        server_sha256=hashlib.sha256(binary.read_bytes()).hexdigest(),
        stand_sha256=hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
    )
    print(json.dumps(data))
