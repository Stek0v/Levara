"""Summarize a project_personal_os capture, retaining the slowest requests."""

from bisect import bisect_left, bisect_right
from hashlib import file_digest
import json
from math import ceil
from pathlib import Path
import sys


def summarize(run):
    samples = run.pop("native")
    calls = run.pop("client")
    spans = run.pop("requests", [])
    ends = [s[-1] for s in samples]
    assert all(a < b for a, b in zip(ends, ends[1:]))
    origin = sum(run.pop("origin_us", [0, 0])) // 2
    zero = calls[0][2]
    syncs = [
        (x["id"], origin + x["bg_sync"][0], x["bg_sync"][1])
        for x in spans
        if "bg_sync" in x
    ]

    def stats(x):
        data = sorted(x)
        return dict(n=len(data), p99=data[ceil(len(data) * 0.99) - 1], maximum=data[-1])

    def windows(i, j):
        a, b = samples[i], samples[j]
        slow = max(range(i + 1, j + 1), key=lambda n: ends[n] - ends[n - 1])
        s = samples[slow]
        delta = [v - u for u, v in zip(a, b)]
        return dict(
            window=[ends[i] - zero, ends[j] - zero],
            swap=delta[1:3],
            compression=delta[3:5],
            disk_ops=delta[5:7],
            disk_us=[t // 1000 for t in delta[7:9]],
            worker=delta[9:13],
            model=delta[13:17],
            longest=[s[0] - ends[slow - 1], s[-1] - s[0]],
            phases=[] if len(s) == 18 else [s[17] - s[0], s[18] - s[17], s[-1] - s[18]],
        )

    run["host"] = windows(0, len(samples) - 1)
    run["wake_late"] = stats(
        max(0, b[0] - a[-1] - 10000) for a, b in zip(samples, samples[1:])
    )
    if spans:
        checkpoints = run.pop("checkpoints", [])
        if checkpoints:
            # One read and four concurrent writes per scheduled round.
            waves = [
                sorted(spans[i : i + 4], key=lambda x: x["commit"][0])
                for i in range(0, len(spans), 5)
            ]
            windows_us = [
                (min(x["total"][0] for x in wave), max(sum(x["total"]) for x in wave))
                for wave in waves
            ]
            run["checkpoint"] = dict(
                duration=stats(x[1] for x in checkpoints),
                overlapping=sum(
                    any(t < end and t + d > start for start, end in windows_us)
                    for t, d in checkpoints
                ),
                slow_commit_position=[
                    sum(wave[j]["commit"][1] > 2000 for wave in waves[10:])
                    for j in range(4)
                ],
            )
        run["server_offset_us"] = origin - zero
        run["clock_uncertainty"] = min(
            c[4] - sum(x["total"]) + 2 for c, x in zip(calls, spans)
        ) - max(c[3] - x["total"][0] - 2 for c, x in zip(calls, spans))
        run["server_us"] = {
            k: stats(x[k][1] for x in spans if k in x)
            for k in (
                "commit",
                "sql_write",
                "embedding",
                "search",
                "hydrate",
                "admission",
                "bg_sync",
                "bg_job",
                "bg_finish",
            )
        }
        run["model_us"] = stats(x["model_us"] for x in spans if "model_us" in x)
        run["outside_embedding"] = stats(
            x["total"][1] - x["embedding"][1] for x in spans if "embedding" in x
        )
    for read in (False, True):
        group = [c for c in calls if (c[1] == "recall_memory") == read]
        report = run["client_read" if read else "client_write"] = dict(
            latency=stats(c[4] - c[3] for c in group),
            late=stats(c[3] - c[2] for c in group),
            due_to_end=stats(c[4] - c[2] for c in group),
            slowest=[],
        )
        if spans and not read:
            blocks = [
                (origin + x["admission"][0], x["admission"][1])
                for x in spans
                if "admission" in x and x["admission"][1] > 4000
            ]
            report["admission_over4"] = len(blocks)
            report["overlap_sync_over2"] = sum(
                any(d > 2000 and z < t + n and z + d > t for _, z, d in syncs)
                for t, n in blocks
            )
            stalls = [(t, d) for _, t, d in syncs if d > 390000]
            report["long_syncs"] = len(stalls)
            during = [
                e - a
                for _, _, _, a, e in group
                if any(t <= a < t + d for t, d in stalls)
            ]
            if during:
                report["during_long_sync"] = stats(during)
        for k, op, due, t, e in sorted(group, key=lambda c: c[4] - c[3], reverse=True)[
            :10
        ]:
            w = windows(bisect_right(ends, t) - 1, bisect_left(ends, e))
            w.update(id=k, op=op, client=[due - zero, t - zero, e - zero])
            if spans:
                x = spans[k - 1]
                assert x["id"] == k and x["op"] == op
                w["request"] = x
                w["overlap_sync"] = [
                    [idx, z - zero, d] for idx, z, d in syncs if z < e and z + d > t
                ]
            report["slowest"].append(w)


if __name__ == "__main__":
    path = Path(sys.argv[1])
    data = json.loads(path.read_text())
    with path.open("rb") as f:
        data["capture_sha256"] = file_digest(f, "sha256").hexdigest()
    for run in data["runs"]:
        summarize(run)
    with Path(sys.argv[2]).open("x") as f:
        json.dump(data, f, ensure_ascii=False, indent=2)
        f.write("\n")
