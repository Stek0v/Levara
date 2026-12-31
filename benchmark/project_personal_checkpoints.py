"""Paired Personal reopens after repeated SQLite checkpoints, with no external SQL between sessions."""

import argparse
from collections import Counter
from contextlib import closing
from hashlib import sha256
import json
from math import ceil
from pathlib import Path
import sqlite3
import struct
import sys
import tempfile
from time import monotonic, sleep

from project_personal import elapsed, pins, require, rpc
from project_personal_create import session
from project_personal_history import seed, check


def wal_header(path):
    with path.open("rb") as wal:
        # The checkpoint sequence at byte 12 can go backwards with a connection pool.
        # Salt-1 advances on WAL restart. Sample only between committed writes.
        return struct.unpack(">I", wal.read(20)[16:20])[0]


def p95(values):
    return sorted(values)[ceil(len(values) * 0.95) - 1]


def write_load(client, path, tag, count, period, totals):
    wal = Path(str(path) + "-wal")
    writes, reads = [], []
    changes = 0
    start = due = monotonic()
    stamp = path.stat().st_mtime_ns
    for i in range(count):
        value = f"{tag}-{i:06d}-" + "v" * 512
        delay = due - monotonic()
        if delay > 0:
            sleep(delay)
        t = monotonic()
        due = t + period
        rpc(
            client,
            "tools/call",
            name="save_memory",
            arguments=dict(
                collection="local",
                key="same",
                value=value,
                room="memory",
                hall="fact",
                pin=True,
            ),
        )
        writes.append(elapsed(t))
        if i == 0:
            initial = wal_header(wal)
            inode = wal.stat().st_ino
        if (i + 1) % 10 == 0 or i + 1 == count:
            t = monotonic()
            pins(client, [value])
            reads.append(elapsed(t))
            current = path.stat().st_mtime_ns
            if current != stamp:
                changes += 1
                stamp = current
    duration = elapsed(start)
    last = wal_header(wal)
    cycles = (last - initial) % (2**32)
    require(wal.stat().st_ino == inode and cycles <= count, "WAL replaced")
    require(changes > 0, ("no main file change during writes", tag))
    for label, values in [("save", writes), ("read", reads)]:
        totals[label].update(values)
    return dict(
        writes=len(writes),
        reads=len(reads),
        load_ms=duration,
        main_changes=changes,
        wal_restarts=cycles,
        save_p95_ms=p95(writes),
        read_p95_ms=p95(reads),
    )


def run(opt, folder):
    variants = ["before", "after"]
    totals = {v: dict(save=Counter(), read=Counter()) for v in variants}
    paths = {}
    for v in variants:
        root = folder / v
        (root / "project").mkdir(parents=True)
        session(opt.before, root, "create")
        path = root / "project/.levara/data/levara.db"
        with closing(sqlite3.connect(path)) as db, db:
            seed(db, opt.size)
        session(getattr(opt, v), root, "prime")
        paths[v] = path
    result = []
    previous = "prime"
    for pair in range(opt.pairs + 1):
        tag = f"session-{pair:03d}"
        for v in variants[:: (-1) ** pair]:
            root = folder / v
            log = root / "log"
            offset = log.stat().st_size
            load = {}

            def workload(client):
                count = opt.long if pair == 0 else opt.writes
                load.update(
                    write_load(
                        client,
                        paths[v],
                        tag,
                        count,
                        opt.period_ms / 1000 if pair == 0 else 0,
                        totals[v],
                    )
                )

            row = session(getattr(opt, v), root, tag, previous, workload)
            with log.open("rb") as stream:
                stream.seek(offset)
                hit = b"Personal history verified on previous close" in stream.read()
            result.append(dict(variant=v, pair=pair, history_reused=hit, **row, **load))
            print(
                v,
                pair,
                hit,
                load["wal_restarts"],
                row["first_ms"],
                file=sys.stderr,
                flush=True,
            )
        previous = tag
    for v in variants:
        session(getattr(opt, v), folder / v, "verify", previous)
        with closing(sqlite3.connect(paths[v])) as db:
            check(db, opt.size)
            require(
                db.execute("PRAGMA integrity_check").fetchall() == [("ok",)],
                "integrity",
            )
            require(
                not db.execute("PRAGMA foreign_key_check").fetchall(), "foreign key"
            )
    return dict(
        sha256={v: sha256(getattr(opt, v).read_bytes()).hexdigest() for v in variants},
        size=opt.size,
        period_ms=opt.period_ms,
        runs=result,
        histograms_ms={
            v: {k: sorted(h.items()) for k, h in totals[v].items()} for v in variants
        },
    )


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    for name in ("before", "after", "work"):
        p.add_argument(name, type=Path)
    p.add_argument("--size", type=int, default=100000)
    p.add_argument("--long", type=int, default=12000)
    p.add_argument("--writes", type=int, default=300)
    p.add_argument("--pairs", type=int, default=32)
    p.add_argument("--period-ms", type=float, default=6)
    opts = p.parse_args()
    require(
        opts.size >= 1000
        and not opts.size % 1000
        and min(opts.long, opts.writes, opts.pairs) > 0
        and opts.period_ms >= 0,
        "invalid options",
    )
    opts.before = opts.before.resolve()
    opts.after = opts.after.resolve()
    with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
        print(json.dumps(run(opts, Path(tmp))))
