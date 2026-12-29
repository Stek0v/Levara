#!/usr/bin/env python3
"""Align Personal client requests, optional server spans and macOS samples."""

from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from time import perf_counter_ns, sleep, time_ns

from unittest.mock import patch

import project_personal_mixed as mixed
import project_personal_migration as migration
import project_personal_phases as phases
from project_personal_mixed import report
from project_personal_integrity import request, require


def observe_with(meter):
    @contextmanager
    def observe(pid, model, out):
        calls = []

        def issue(seq, due, sock, op, **args):
            start = perf_counter_ns() // 1000
            reply = request(
                sock,
                "/mcp",
                dict(
                    jsonrpc="2.0",
                    id=seq,
                    method="tools/call",
                    params=dict(name=op, arguments=args),
                ),
            )
            require(
                reply["id"] == seq and not reply["result"].get("isError"), (seq, op)
            )
            result = reply["result"]
            value = result.get("structuredContent") or json.loads(
                result["content"][0]["text"]
            )
            calls.append([seq, op, int(due * 1e6), start, perf_counter_ns() // 1000])
            return value

        with (
            tempfile.TemporaryFile() as f,
            subprocess.Popen(
                [meter, str(pid), str(model)],
                stdin=subprocess.PIPE,
                stdout=f,
                stderr=subprocess.PIPE,
            ) as probe,
        ):
            try:
                require(
                    probe.stderr.readline() == b"ready\n", "macOS probe unavailable"
                )
                offset = time_ns() - perf_counter_ns()
                yield issue
                # Darwin uptime stops during sleep. Never treat a suspended
                # session as uninterrupted, even if the request counts match.
                drift = time_ns() - perf_counter_ns() - offset
                out["clock_drift_ms"] = round(drift / 1e6, 3)
                require(abs(drift) < 500_000_000, "wall clock discontinuity")
                sleep(0.04)  # bracket the last request
            finally:
                probe.stdin.close()
                require(probe.wait(timeout=5) == 0, "macOS probe failed")
            f.seek(0)
            samples = [list(map(int, row.split())) for row in f]
        require(len(calls) == 160 * out["cycles"], "call count")
        require(
            samples[0][-1] <= min(c[3] for c in calls)
            and max(c[-1] for c in calls) <= samples[-1][0],
            "clock/coverage",
        )
        out["client"] = sorted(calls)
        out["native"] = samples

    return observe


@contextmanager
def replay_questions():
    # The fixture already asks for the exact question vectors before the
    # barrier. Replay them through the same HTTP proxy in both timed runs.
    questions = [q for _, q in mixed.CASES]
    vectors = {}
    post = mixed.post

    def prepare(port, texts):
        rows = post(port, texts)
        if texts == questions:
            vectors.update(zip(questions, rows, strict=True))
        return rows

    def replay(port, texts):
        return [vectors[q] for q in texts]

    with patch.object(mixed, "post", prepare), patch.object(migration, "post", replay):
        yield


def experiment(cache, weights, left, right, dest, cycles, trace, replay=False):
    observe = observe_with(cache / "meter")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-os-") as tmp:
        root = Path(tmp).resolve()
        raw = root / "raw"
        if trace:
            phases.run(left, right, weights, cache, raw, cycles, observe)
        elif replay:
            with replay_questions():
                report(root, left, right, weights, cache, raw, cycles, True, observe)
        else:
            report(root, left, right, weights, cache, raw, cycles, True, observe)
        data = json.loads(raw.read_text())
        data["question_replay"] = replay
    for r in data["runs"]:
        clients = r["client"]
        if trace:
            spans = r["requests"]
            for i, (c, x) in enumerate(zip(clients, spans, strict=True), 1):
                require(i == c[0] == x["id"] and c[1] == x["op"], "id mismatch")
            lo = max(c[3] - x["total"][0] - 2 for c, x in zip(clients, spans))
            hi = min(c[4] - sum(x["total"]) + 2 for c, x in zip(clients, spans))
            require(lo <= hi, (lo, hi))
            r["origin_us"] = [lo, hi]
    for f in [
        Path(__file__),
        Path(phases.__file__),
        Path(__file__).parent / "native" / "personal_os.c",
    ]:
        data[f.name] = hashlib.sha256(f.read_bytes()).hexdigest()
    with dest.open("x") as f:
        json.dump(data, f, separators=(",", ":"))


if __name__ == "__main__":
    cache, weights, left, right, dest = map(Path, sys.argv[1:6])
    flags = sys.argv[7:]
    require(flags in ([], ["--trace"], ["--replay"]), "invalid mode")
    experiment(
        cache,
        weights,
        left,
        right,
        dest,
        int(sys.argv[6]),
        "--trace" in flags,
        "--replay" in flags,
    )
