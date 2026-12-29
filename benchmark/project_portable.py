#!/usr/bin/env python3
"""Check project boundaries with real, isolated Levara servers on macOS."""
import json
from pathlib import Path
import sys
import tempfile

from project_idle import serve, vector


def pins(server, *expected):
    result = json.loads(server.tool("wake_up", max_tokens=500))
    values = sorted(row["value"] for row in result.get("pinned") or [])
    if values != sorted(expected):
        raise RuntimeError((values, expected))


def save(server, collection, value):
    server.tool("save_memory", collection=collection, key="same", value=value,
                room="memory", hall="fact", pin=True, pin_priority=8)


def check(binary, root):
    # The legacy, unscoped session is a control for the same anonymous owner.
    shared = root / "shared"
    shared.mkdir()
    with serve(binary, shared, "1m") as s:
        s.connect()
        save(s, "first", "red")
        save(s, "second", "blue")
        pins(s, "red", "blue")
        s.tool("set_context", collection="first")
        pins(s, "red")
    print("shared: 2 pins before selection, 1 after")

    # Diagnostic controls. Report how the shared server handles bad roots.
    bad = shared / "data/bench/collections/unrelated"
    bad.mkdir(parents=True)
    (bad / "meta.json").write_text("{")
    try:
        with serve(binary, shared, "1m") as s:
            s.connect()
            s.tool("set_context", collection="first")
            pins(s, "red")
            print("shared: healthy collection still readable")
    except RuntimeError as err:
        if 'read metadata for "unrelated"' not in str(err):
            raise
        print("shared: unrelated metadata blocked startup")

    broken = root / "broken"
    (broken / "levara.db").mkdir(parents=True)
    try:
        with serve(binary, broken, "1m") as s:
            s.connect()
            s.tool("wake_up")
    except RuntimeError as err:
        if "database not configured" not in str(err):
            raise
        print("bad SQLite path: HTTP health succeeded but wake_up failed")
    else:
        raise RuntimeError("expected unusable database")

    # Each project has the same collection, memory key and native record ID.
    for i, marker in enumerate(("red", "blue")):
        work = root / marker / ".levara"
        work.mkdir(parents=True)
        with serve(binary, work, "1m") as s:
            s.connect()
            pins(s)
            save(s, "local", marker)
            pins(s, marker)
            s.post("insert", collection="direct", id="same", vector=vector(i),
                   metadata={"marker": marker})
            if i:
                s.crash()
    print("separate: empty on first open, 1 own pin after save")

    # Change both paths before opening either project.
    (root / "blue").rename(root / "offline")
    (root / "red").rename(root / "moved")
    with serve(binary, root / "moved/.levara", "1m", node_id="another-host") as s:
        s.connect()
        pins(s, "red")
        try:
            rows = s.post("search", collection="direct", vector=vector(0), k=1)["results"]
        except RuntimeError as err:
            if "not found" not in str(err) or "direct" not in str(err):
                raise
            rows = []
        print("different node ID: own pin, direct records:", len(rows))

    with (serve(binary, root / "moved/.levara", "1m") as first,
          serve(binary, root / "offline/.levara", "1m") as second):
        for i, (s, marker) in enumerate(((first, "red"), (second, "blue"))):
            s.connect()
            s.tool("set_context", collection="local")
            pins(s, marker)
            records = s.post("search", collection="direct", vector=vector(i), k=1)["results"]
            if (len(records) != 1 or records[0]["id"] != "same"
                    or records[0]["metadata"]["marker"] != marker):
                raise RuntimeError(records)
        pins(first, "red")
        pins(second, "blue")
    if (root / "red").exists() or (root / "blue").exists():
        raise RuntimeError("an old root was recreated")
    print("both moved roots: concurrent servers recovered separate pins and direct records")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="lv-portable-") as tmp:
        check(Path(sys.argv[1]).resolve(strict=True), Path(tmp))
