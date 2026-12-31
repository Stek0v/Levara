"""Exercise Personal startup with deterministic SQL history and damaged generation heads."""

import argparse
from contextlib import closing
from hashlib import sha256
import json
from pathlib import Path
import sqlite3
import tempfile

from project_personal import require
from project_personal_create import session


def seed(db, n):
    # Recreate every tenth key, and leave the next one deleted.
    rows = (
        (
            sha256(str(i).encode()).hexdigest()[:32],
            f"key-{i}",
            "history " * 24,
            f"owner-{i % 3}",
            f"col-{i % 7}",
        )
        for i in range(n)
    )
    db.executemany(
        "INSERT INTO memories(id,key,value,owner_id,collection_name) VALUES(?,?,?,?,?)",
        rows,
    )
    db.execute("DELETE FROM memories WHERE key LIKE 'key-%0' OR key LIKE 'key-%1'")
    db.execute("""INSERT INTO memories(id,key,value,owner_id,collection_name)
      SELECT 'b-'||memory_id,key,'replacement',owner_id,collection_name
      FROM memory_sync_deletions WHERE key LIKE 'key-%0'""")


def check(db, n):
    for table, count in [
        ("memories", 9 * n // 10 + 1),
        ("memory_sync_deletions", n // 5),
        ("memory_sync_incarnations", 11 * n // 10 + 1),
        ("memory_sync_aliases", 11 * n // 10 + 1),
        ("memory_sync_heads", n + 1),
    ]:
        actual = db.execute(f"SELECT COUNT(*) FROM {table}").fetchone()[0]
        require(actual == count, (table, actual, count))
    require(
        db.execute("""SELECT count(*) FROM memory_sync_heads WHERE
      generation<>CASE WHEN logical_key LIKE 'key-%0' THEN 1 ELSE 0 END""").fetchone()
        == (0,),
        "bad generation",
    )
    require(
        db.execute("""SELECT COUNT(*) FROM memory_sync_incarnations i LEFT JOIN memory_sync_aliases a ON a.alias_id=i.memory_id
        WHERE a.memory_id IS NOT i.memory_id""").fetchone()
        == (0,),
        "canonical alias",
    )
    require(db.execute("PRAGMA quick_check").fetchone() == ("ok",), "quick_check")


def ledger(db):
    digest = sha256()
    for table in ("heads", "aliases", "incarnations", "deletions"):
        order = "1,2,3" if table in ("heads", "deletions") else "1"
        for row in db.execute(f"SELECT * FROM memory_sync_{table} ORDER BY {order}"):
            digest.update(repr(row).encode())
    return digest.digest()


def scenario(opts, folder, n):
    state = {}
    for variant in ["before", "after"]:
        root = folder / variant
        (root / "project").mkdir(parents=True)
        session(opts.before, root, "create")
        path = root / "project/.levara/data/levara.db"
        with closing(sqlite3.connect(path)) as db, db:
            seed(db, n)
        state[variant] = (root, path)
    previous = dict.fromkeys(state, "create")
    runs = []
    phases = ["rebuild"] if opts.rebuild else ["first", "open", "repair"]
    for phase in phases:
        for pair in range(1 if phase == "first" else opts.pairs):
            for variant in list(state)[:: (-1) ** pair]:
                root, path = state[variant]
                if phase in ("repair", "rebuild"):
                    with closing(sqlite3.connect(path)) as db, db:
                        if phase == "rebuild":
                            # Only fresh generation-zero rows can be reconstructed from current values.
                            expected = ledger(db)
                            db.execute("DELETE FROM memory_sync_heads")
                            # Offline fixture only. Normal writers cannot discard this history.
                            db.execute("DROP TRIGGER memory_sync_alias_retained")
                            db.execute("DROP TRIGGER memory_sync_incarnation_retained")
                            db.execute("DELETE FROM memory_sync_aliases")
                            removed = db.execute("""DELETE FROM memory_sync_incarnations WHERE generation=0
                                AND state='active' AND logical_key LIKE 'key-%'""").rowcount
                            require(removed == 8 * n // 10, "unexpected rebuild size")
                        if phase == "repair":
                            affected = db.execute(
                                "DELETE FROM memory_sync_heads WHERE logical_key LIKE 'key-%00' OR logical_key='key-0'"
                            ).rowcount
                            require(affected == n // 100, "damage")
                value = f"{phase}-{pair}"
                log = root / "log"
                offset = log.stat().st_size
                result = session(getattr(opts, variant), root, value, previous[variant])
                with log.open("rb") as stream:
                    stream.seek(offset)
                    reused = (
                        b"Personal history verified on previous close" in stream.read()
                    )
                require(not reused or phase == "open", "unexpected history reuse")
                result["history_reused"] = reused
                previous[variant] = value
                runs.append(
                    dict(size=n, phase=phase, pair=pair, variant=variant, **result)
                )
                # A separate SQLite connection can change file metadata. Keep it
                # out of the entire clean series, including the first transition.
                if phase == "first" or (phase == "open" and pair + 1 < opts.pairs):
                    continue
                with closing(sqlite3.connect(path)) as db:
                    require(
                        db.execute("SELECT COUNT(*) FROM memory_sync_heads").fetchone()
                        == (n + 1,),
                        "missing heads",
                    )
                    require(
                        db.execute(
                            "SELECT generation FROM memory_sync_heads WHERE logical_key='key-100'"
                        ).fetchone()
                        == (1,),
                        "stale head",
                    )
                    if phase == "rebuild":
                        require(ledger(db) == expected, "history changed")
                    if pair == opts.pairs - 1:
                        check(db, n)
    return runs


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    for name in ["before", "after", "work"]:
        p.add_argument(name, type=Path)
    p.add_argument(
        "--rebuild",
        action="store_true",
        help="restore all heads, self aliases and fresh synthetic rows",
    )
    p.add_argument("--pairs", type=int, default=5)
    p.add_argument("--sizes", nargs="+", type=int, default=[10000, 50000, 100000])
    opts = p.parse_args()
    require(
        opts.pairs > 0 and all(n >= 1000 and not n % 1000 for n in opts.sizes),
        "invalid sizes",
    )
    opts.before = opts.before.resolve()
    opts.after = opts.after.resolve()
    report = dict(
        sha256={
            v: sha256(getattr(opts, v).read_bytes()).hexdigest()
            for v in ["before", "after"]
        },
        runs=[],
    )
    for n in opts.sizes:
        with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
            report["runs"].extend(scenario(opts, Path(tmp), n))
    print(json.dumps(report))
