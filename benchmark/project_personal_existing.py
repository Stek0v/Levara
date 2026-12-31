"""Reopen a populated P0 project, then check repair, downgrade and rejection."""

import argparse
from contextlib import contextmanager, closing
import hashlib
import json
from pathlib import Path
import sqlite3
import tempfile
from project_personal_integrity import (
    personal,
    call,
    control,
    process,
    wait_for,
    require,
)
from project_personal_create import session


@contextmanager
def reopen(binary, state):
    with process(
        [binary, "personal", "serve", "-state", state],
        state.parent,
        {"HOME": str(state.parent)},
    ):
        wait_for(lambda: (state / "registry.sock").is_socket())
        yield


def run(root, old, new, pairs):
    project = root / "project"
    project.mkdir()
    state = root / "state"
    data = project / ".levara/data"
    db = data / "levara.db"
    results = []
    for i in range(pairs):
        for label, binary in [("before", old), ("after", new)][:: (-1) ** i]:
            with reopen(old, state), personal(state, project=str(project)) as sock:
                if not results:
                    for k in range(1000):
                        call(
                            sock,
                            "save_memory",
                            collection="local",
                            key=f"row{k}",
                            value=f"garden {k}",
                            room="memory",
                            hall="fact",
                        )
                call(
                    sock,
                    "save_memory",
                    collection="local",
                    key="same",
                    value="create",
                    room="memory",
                    hall="fact",
                    pin=True,
                )
            results.append(
                dict(pair=i, variant=label, **session(binary, root, "reopen"))
            )

    with closing(sqlite3.connect(db)) as con:
        con.execute("ALTER TABLE task_receipts DROP COLUMN request_digest")
        con.execute("DELETE FROM memory_sync_heads WHERE logical_key='row0'")
        # Simulate a project from the full toolset. Core creates no job table.
        con.execute("""CREATE TABLE IF NOT EXISTS consolidation_jobs (
            id TEXT PRIMARY KEY, owner_id TEXT NOT NULL DEFAULT '',
            status TEXT NOT NULL, args_json TEXT NOT NULL,
            result_text TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '',
            candidates INTEGER NOT NULL DEFAULT 0, clusters INTEGER NOT NULL DEFAULT 0,
            actions INTEGER NOT NULL DEFAULT 0, llm_calls INTEGER NOT NULL DEFAULT 0,
            created_at TEXT NOT NULL, updated_at TEXT NOT NULL)""")
        con.execute(
            "INSERT INTO consolidation_jobs(id,status,args_json,created_at,updated_at) VALUES('foo','running','{}','then','then')"
        )
        con.commit()
    for binary in (new, old, new):
        with reopen(binary, state), personal(state, project=str(project)) as sock:
            call(sock, "wake_up", collection="local", max_tokens=300)
        with closing(sqlite3.connect(db)) as con:

            def scalar(sql):
                return con.execute(sql).fetchone()[0]

            require(scalar("PRAGMA integrity_check") == "ok", "integrity")
            require(
                scalar(
                    "SELECT COUNT(*) FROM memories WHERE key LIKE 'row%' AND value='garden '||substr(key,4)"
                )
                == 1000,
                "memory",
            )
            require(
                scalar(
                    "SELECT COUNT(*) FROM memory_index_jobs j JOIN memories m ON j.memory_id=m.id WHERE m.key LIKE 'row%' AND j.status='pending'"
                )
                == 1000,
                "outbox",
            )
            require(
                scalar(
                    "SELECT COUNT(*) FROM memory_sync_heads WHERE logical_key='row0'"
                )
                == 1,
                "heads",
            )
            require(
                scalar("SELECT status FROM consolidation_jobs WHERE id='foo'")
                == "failed",
                "interrupted consolidation",
            )
            con.execute("select request_digest from task_receipts")
    with closing(sqlite3.connect(db)) as con:
        con.execute(
            "UPDATE personal_project SET id='00000000-0000-4000-8000-000000000000'"
        )
        con.commit()
        require(
            con.execute("PRAGMA journal_mode=delete").fetchone() == ("delete",),
            "journal mode",
        )

    def snapshot():
        return {
            p.relative_to(data): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in data.rglob("*")
            if p.is_file()
        }

    before = snapshot()
    with reopen(new, state):
        try:
            control(state, action="mcp", project=str(project))
        except RuntimeError as err:
            require("stopped before readiness" in str(err), err)
        else:
            raise RuntimeError("accepted wrong UUID")
    require(snapshot() == before, "foreign files changed")
    return dict(
        records=1000,
        pending=1000,
        repair_and_rollback=True,
        wrong_uuid_unchanged=True,
        runs=results,
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "work"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--pairs", type=int, default=32)
    args = parser.parse_args()
    require(args.pairs > 0, "invalid pair count")
    with tempfile.TemporaryDirectory(dir=args.work.resolve()) as tmp:
        print(
            json.dumps(
                run(Path(tmp), args.before.resolve(), args.after.resolve(), args.pairs)
            )
        )
