"""Paired, offline Personal creation and reopen through the actual stdio bridge."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import ctypes
from hashlib import sha256
import json
import os
from pathlib import Path
import resource
import subprocess
import tempfile
from threading import Event
from time import monotonic

from project_idle import libproc, usage
from project_personal import elapsed, pins, require, rpc, stop, wait_for
from project_personal_integrity import listing, process


def cpu():
    # The registry waits for its workers, including the old staging server.
    r = resource.getrusage(resource.RUSAGE_CHILDREN)
    return r.ru_utime + r.ru_stime


def workers(pid):
    if libproc:
        ids = (ctypes.c_int * 8)()
        n = libproc.proc_listchildpids(pid, ids, ctypes.sizeof(ids))
        require(0 <= n < len(ids), "child enumeration failed")
        return set(ids[:n])

    ids = set()
    for path in Path(f"/proc/{pid}/task").glob("*/children"):
        try:
            ids.update(map(int, path.read_text().split()))
        except FileNotFoundError:
            pass  # Thread exited.
    return ids


def sample(registry, bridge, done):
    seen = set()
    peak = 0
    while not done.is_set():
        children = workers(registry)
        seen.update(children)
        total = usage(registry)["rss"]
        for pid in children | {bridge}:
            try:
                total += usage(pid)["rss"]
            except OSError:
                pass  # A transient process may exit between enumeration and sampling.
        peak = max(peak, total)
        done.wait(0.002)
    return seen, round(peak / 2**20, 2)


def session(binary, root, phase, expected="create", workload=None):
    state = root / "state"
    project = root / "project"
    env = {"HOME": str(root)}
    cmd = [binary, "personal"]
    initial = cpu()
    with process([*cmd, "serve", "-state", state], root, env) as registry:
        wait_for(lambda: (state / "registry.sock").is_socket())
        with (root / "log").open("a") as log, ThreadPoolExecutor(1) as pool:
            done = Event()
            start = monotonic()
            with subprocess.Popen(
                [*cmd, "mcp", "-state", state, "-project", project],
                env=env,
                cwd=root,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=log,
                text=True,
            ) as bridge:
                watch = pool.submit(sample, registry.pid, bridge.pid, done)
                try:
                    reply = rpc(
                        bridge,
                        "initialize",
                        protocolVersion="2025-03-26",
                        capabilities={},
                        clientInfo=dict(name="lab", version="1"),
                    )
                    require(reply["toolset"]["name"] == "core", reply)
                    init = elapsed(start)
                    pins(bridge, [] if phase == "create" else [expected])
                    first = elapsed(start)
                    (info,) = listing(state).values()
                    if workload is not None:
                        workload(bridge)
                    start = monotonic()
                    rpc(
                        bridge,
                        "tools/call",
                        name="save_memory",
                        arguments=dict(
                            collection="local",
                            key="same",
                            value=phase,
                            room="memory",
                            hall="fact",
                            pin=True,
                        ),
                    )
                    save = elapsed(start)
                    pins(bridge, [phase])
                    start = monotonic()
                    stop(bridge)
                    close = elapsed(start)
                finally:
                    done.set()
            seen, peak = watch.result()
            require(info["pid"] in seen, "missed active worker")
        (closed,) = listing(state).values()
        require(closed["pid"] == closed["clients"] == 0, "project retained")
    return dict(
        init_ms=init,
        first_ms=first,
        save_ms=save,
        close_ms=close,
        cpu_ms=round(1000 * (cpu() - initial), 3),
        peak_rss_mib=peak,
        observed_workers=len(seen),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "work"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--pairs", type=int, default=32)
    opts = parser.parse_args()
    binaries = {"before": opts.before.resolve(), "after": opts.after.resolve()}
    require(opts.pairs > 0 and opts.work.is_dir(), "invalid inputs")
    for path in binaries.values():
        require(path.is_file() and os.access(path, os.X_OK), path)
    result = dict(
        sha256={k: sha256(v.read_bytes()).hexdigest() for k, v in binaries.items()},
        runs=[],
    )
    for pair in range(opts.pairs):
        for label in list(binaries)[:: (-1) ** pair]:
            with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
                root = Path(tmp)
                (root / "project").mkdir()
                for phase in ("create", "reopen"):
                    result["runs"].append(
                        dict(
                            pair=pair,
                            variant=label,
                            phase=phase,
                            **session(binaries[label], root, phase),
                        )
                    )
    print(json.dumps(result, indent=2))
