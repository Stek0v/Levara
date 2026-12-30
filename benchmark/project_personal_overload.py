"""Mixed Personal workload with a deterministic backlog before the first deletes."""

from contextlib import contextmanager, nullcontext
import hashlib
import json
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

import project_personal_migration as migration
import project_personal_mixed as mixed
from project_personal_integrity import require


def prepare(cache, weights):
    migration.precompute(cache, weights, mixed.N)
    edits = [k + " " + v + " обновлено" for k, v in migration.corpus(64)[32:]]
    questions = [q for _, q in migration.CASES]
    extra = {}
    with migration.encoder(cache, weights, "768") as model:
        for texts in (edits, questions):
            extra.update(zip(texts, migration.post(model.port_full, texts), strict=True))
    with (cache / "extra.json").open("x") as f:
        json.dump(extra, f)


@contextmanager
def replay(cache):
    vectors = json.loads((cache / "extra.json").read_text())

    def post(port, texts):
        return [vectors[t] for t in texts]

    def recorded(*args):
        return nullcontext(SimpleNamespace(pid=None, port_full=None))

    with (
        patch.object(migration, "encoder", recorded),
        patch.object(migration, "post", post),
        patch.object(mixed, "post", post),
    ):
        yield


def run(cache, weights, left, right, dest, cycles):
    require(cycles > 0, "positive cycle count required")
    with (
        tempfile.TemporaryDirectory(dir=cache) as tmp,
        patch.object(migration.Replay, "protocol_version", "HTTP/1.1"),
        patch.object(migration.Replay, "disable_nagle_algorithm", True),
        replay(cache) if weights is None else nullcontext(),
    ):
        root = Path(tmp)
        raw = root / "report.json"
        mixed.report(root, left, right, weights, cache, raw, cycles, True, fresh=True, overload=True)
        data = json.loads(raw.read_text())
        data["query_replay"] = weights is None
        for path in (cache / "vectors", cache / "extra.json", Path(__file__)):
            data[path.name + "_sha256"] = hashlib.sha256(path.read_bytes()).hexdigest()
        for row in data["runs"]:
            require(row["peak_mib"] > 0 and row["load_cpu_s"] > 0, "missing process sample")
            row["one_core_pct"] = round(100 * row["load_cpu_s"] / row["elapsed_s"], 2)
        with dest.open("x") as f:
            json.dump(data, f, indent=2)
            f.write("\n")


if __name__ == "__main__":
    cache = Path(sys.argv[1]).resolve()
    if sys.argv[2] == "prepare":
        prepare(cache, Path(sys.argv[3]).resolve())
    else:
        model = None if sys.argv[2] == "replay" else Path(sys.argv[2]).resolve()
        run(cache, model, *(Path(p).resolve() for p in sys.argv[3:6]), int(sys.argv[6]))
