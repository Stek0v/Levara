"""Exercise Personal history invalidation against disposable databases only."""

from contextlib import closing
from pathlib import Path
import json
import os
import sqlite3
import sys
import tempfile

from project_personal_create import session
from project_personal_existing import reopen
from project_personal_history import seed, check
from project_personal_integrity import personal, call, control, require


def verify(binary, root):
    state, project = root / "state", root / "project"
    project.mkdir()
    data = project / ".levara/data/levara.db"
    session(binary, root, "create")
    with closing(sqlite3.connect(data)) as db, db:
        seed(db, 10000)

    def hits():
        return (
            (root / "log")
            .read_bytes()
            .count(b"Personal history verified on previous close")
        )

    def repeat(value, prior, reused):
        n = hits()
        session(binary, root, value, prior)
        require(hits() == n + int(reused), ("reuse", value, hits(), n))

    def reject():
        with reopen(binary, state):
            try:
                control(state, action="mcp", project=str(project))
            except RuntimeError as err:
                require("stopped before readiness" in str(err), err)
            else:
                raise RuntimeError("accepted damaged history")

    repeat("seed", "create", False)
    repeat("healthy", "seed", True)
    with reopen(binary, state), personal(state, project=str(project)) as sock:
        with closing(sqlite3.connect(data)) as db, db:
            db.execute("DELETE FROM memory_sync_heads WHERE logical_key='key-100'")
        call(
            sock,
            "save_memory",
            collection="local",
            key="same",
            value="live",
            room="memory",
            hall="fact",
            pin=True,
        )
    repeat("restored", "live", False)
    with closing(sqlite3.connect(data)) as db:
        check(db, 10000)
    with (
        reopen(binary, state),
        personal(state, project=str(project), kill=True) as sock,
    ):
        call(
            sock,
            "save_memory",
            collection="local",
            key="same",
            value="ack",
            room="memory",
            hall="fact",
            pin=True,
        )
    repeat("crash", "ack", False)
    with closing(sqlite3.connect(data)) as db, db:
        db.execute("DELETE FROM memory_sync_heads WHERE logical_key='key-100'")
        db.execute(
            "INSERT INTO memory_sync_deletions SELECT id,owner_id,collection_name,key,'2026-12-31T00:00:00Z' FROM memories WHERE key='same'"
        )
    reject()
    with closing(sqlite3.connect(data)) as db, db:
        require(
            db.execute(
                "SELECT COUNT(*) FROM memory_sync_heads WHERE logical_key='key-100'"
            ).fetchone()
            == (0,),
            "partial repair",
        )
        db.execute("DELETE FROM memory_sync_deletions WHERE key='same'")
    repeat("fixed", "crash", False)
    repeat("warm", "fixed", True)
    with closing(sqlite3.connect(data.as_uri() + "?immutable=1", uri=True)) as db:
        check(db, 10000)
        page = db.execute(
            "SELECT rootpage FROM sqlite_schema WHERE name='memory_sync_incarnations'"
        ).fetchone()[0]
        size = db.execute("PRAGMA page_size").fetchone()[0]
    require(page > 1 and not Path(str(data) + "-wal").exists(), "invalid fault target")
    st = data.stat()
    with data.open("r+b") as out:
        out.seek((page - 1) * size)
        out.write(bytes([255]))
    os.utime(data, ns=(st.st_atime_ns, st.st_mtime_ns))
    reject()
    require(
        "malformed" in (root / "log").read_text().lower(),
        "expected SQLite corruption error",
    )
    print(
        json.dumps(
            dict(
                live_writer_repaired=True,
                ack_after_kill=True,
                conflict_rolled_back=True,
                damaged_page_rejected=True,
            )
        )
    )


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(dir=Path(sys.argv[2]).resolve()) as temp:
        verify(Path(sys.argv[1]).resolve(), Path(temp))
