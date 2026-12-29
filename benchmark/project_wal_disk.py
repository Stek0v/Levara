#!/usr/bin/env python3
"""Paired WAL runs under controlled synchronous writes to the same volume."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time

from project_wal_multi import datasets, fixture, lab, require, sha, trial


@contextlib.contextmanager
def pressure(binary, work, workers):
    result = {}
    if not workers:
        yield result
        return
    require(shutil.disk_usage(work).free > 3*2**30, "disk reserve")
    with subprocess.Popen([binary, str(workers)], cwd=work, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          env=dict(os.environ, GOMAXPROCS="2"), text=True) as proc:
        try:
            require(proc.stdout.readline().strip() == "ready", "disk worker startup")
            cpu = lab.usage(proc.pid)["cpu_s"]
            yield result
            cpu = lab.usage(proc.pid)["cpu_s"] - cpu
            out, _ = proc.communicate("\n", timeout=30)
            require(proc.returncode == 0, "disk worker failure")
            result.update(json.loads(out), cpu_ms=round(cpu*1000, 3))
        finally:
            if proc.poll() is None:
                proc.kill()


def calibrate(binary, root):
    rows = []
    levels = [1, 2, 4, 8, 16, 32]
    for seq in (levels, levels[::-1], levels):
        for n in seq:
            with pressure(binary, root, n) as row:
                time.sleep(2)
            rows.append(row)
            print(n, round(row["ops_s"]), round(row["p95_ms"], 2), flush=True)
    return dict(driver=sha(binary), rows=rows)


def run(args):
    lab.pgbin = args.pgbin.resolve(strict=True)
    driver = args.driver.resolve(strict=True)
    require(args.pairs > 0, "arguments")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-disk-") as tmp:
        root = Path(tmp)
        if args.case == "calibrate":
            return calibrate(driver, root)
        cases = datasets(args.collections.resolve(strict=True), None)
        if args.dim == 768:
            next(cases)
        x = next(cases)[2]
        require(x.shape[1] == args.dim, "wrong dimension")
        binaries = {"before": args.before.resolve(strict=True), "after": args.after.resolve(strict=True)}
        seed = root/"seed"
        hot, side, meta = fixture(binaries["before"], seed, x)
        traced = args.case == "trace"
        if traced:
            binaries = {k: v.parent/(k+"-diag")/"natural" for k, v in binaries.items()}
        scenario = "idle" if args.case == "solo" else "busy"
        n = 0 if args.case == "quiet" else args.workers
        rows = []
        for i in range(args.pairs):
            order = ["before", "after"]
            if (i + int(args.engine == "pg")) % 2:
                order.reverse()
            for mode in order:
                with tempfile.TemporaryDirectory(dir=tmp) as work:
                    drive = pressure(driver, Path(work), n)
                    r = trial(binaries[mode], seed, Path(work), args.engine, hot, side, scenario,
                              drive=drive, traced=traced)
                rows.append(dict(mode=mode, pair=i+1, **r))
                print(args.case, args.dim, i+1, mode, r["ms"], r["side_write"]["service"]["p95_ms"],
                      (r.get("active_wal") or {}).get("groups"), flush=True)
        return dict(dim=args.dim, engine=args.engine, case=args.case, driver=sha(driver), fixture=meta,
                    sha256={k: sha(v) for k, v in binaries.items()}, rows=rows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "collections", "driver", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--dim", type=int, choices=[256, 768], default=256)
    parser.add_argument("--engine", choices=["sqlite", "pg"], default="sqlite")
    parser.add_argument("--pairs", type=int, default=6)
    parser.add_argument("--workers", type=int, choices=[1, 2, 4, 8, 16, 32], default=4)
    parser.add_argument("--case", choices=["calibrate", "quiet", "solo", "busy", "trace"], default="busy")
    args = parser.parse_args()
    with args.output.open("x") as f:
        json.dump(run(args), f, indent=2)
        f.write("\n")
