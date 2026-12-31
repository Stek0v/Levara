"""Paired Personal workload on a disposable, already mounted 256 MiB image."""

from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import shutil
import sys
import tempfile
from threading import current_thread
from unittest.mock import patch

import project_personal_lazy as lazy
from project_personal_integrity import require
from project_personal_migration import Replay, replay_encoder
from project_personal_mixed import report
from project_personal_os import observe_with
from project_personal_os_summary import summarize

MIB = 1 << 20


class Traffic(list):
    # ThreadingHTTPServer uses one thread per accepted TCP connection.
    def clear(self):
        super().clear()
        self.connections = set()

    def extend(self, texts):
        self.connections.add(current_thread())
        super().extend(texts)


def run(cache, weights, left, right, dest, cycles):
    mount = cache / "d"
    require(
        not mount.is_symlink()
        and mount.stat().st_dev != cache.stat().st_dev
        and 250 * MIB <= shutil.disk_usage(mount).total <= 256 * MIB,
        "expected private 256 MiB volume",
    )
    docs, queries = Traffic(), Traffic()
    connections = []

    docs.clear()
    queries.clear()

    @contextmanager
    def track(*args):
        with replay_encoder(*args) as (model, server, rows):
            server.seen, server.asked = docs, queries
            yield model, server, rows

    @contextmanager
    def observe(pid, model, out):
        with tempfile.TemporaryFile(dir=mount) as ballast:
            block = bytes(MIB)
            count = shutil.disk_usage(mount).free // MIB - 24
            require(0 <= count <= 232, "insufficient space")
            for _ in range(count):
                ballast.write(block)
            ballast.flush()
            start = shutil.disk_usage(mount).free
            require(24 * MIB <= start < 26 * MIB, "unexpected free space")
            with observe_with(cache / "meter")(pid, model, out) as issue:
                yield issue
            out["free_bytes"] = [start, shutil.disk_usage(mount).free]
            connections.append((docs.connections, queries.connections))

    with (
        tempfile.TemporaryDirectory(dir=mount) as tmp,
        tempfile.TemporaryDirectory(dir=cache) as output,
        patch.object(lazy, "replay_encoder", track),
        patch.object(Replay, "protocol_version", "HTTP/1.1"),
        patch.object(Replay, "disable_nagle_algorithm", True),
    ):
        raw = Path(output) / "raw"
        report(
            Path(tmp), left, right, weights, cache, raw, cycles, True, observe, fresh=True
        )
        data = json.loads(raw.read_text())
        data["transport_sha256"] = hashlib.sha256(
            Path(__file__).read_bytes()
        ).hexdigest()
        for row, (d, q) in zip(data["runs"], connections, strict=True):
            row["connections"] = dict(
                documents=len(d), queries=len(q), shared=len(d & q)
            )
            require(row["questions"] == cycles * 32, "model call count")
            summarize(row)
    with dest.open("x") as f:
        json.dump(data, f, ensure_ascii=False, indent=2)
        f.write("\n")


if __name__ == "__main__":
    run(*map(Path, sys.argv[1:6]), int(sys.argv[6]))
