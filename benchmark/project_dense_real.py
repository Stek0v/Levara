#!/usr/bin/env python3
"""Compare dense search on anonymous numeric fixtures with private macOS servers."""
import argparse
import contextlib
import json
from pathlib import Path
import shutil
import struct
import subprocess
import tempfile

import numpy as np

import project_idle as lab
from project_dense_cpu import trial
from project_pressure import coverage, graph, insert, require, wait_eviction
from project_reader import sha
from project_stream import measure


def vectors(wal, dim):
    # Read a stable byte image. Never point a server at the source.
    def stamp(stat):
        return stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns

    before = stamp(wal.stat())
    data = wal.read_bytes()
    if stamp(wal.stat()) != before or len(data) != before[2]:
        raise ValueError("WAL changed during extraction")
    live = {}
    pos = 0
    count = 0
    while pos < len(data):
        size, op, length = struct.unpack_from("<IBI", data, pos)
        end = pos + 4 + size
        pos += 9
        if not 0 < length <= 1 << 20 or pos + length + 20 > end or end > len(data):
            raise ValueError("invalid WAL size")
        key = data[pos:pos + length]
        if key.startswith(b"_levara_archive_part_v1_"):
            raise ValueError("archive tails require native replay")
        pos += length
        width, = struct.unpack_from("<I", data, pos)
        pos += 4
        if op not in (1, 2) or width != (4 * dim if op == 1 else 0):
            raise ValueError("invalid operation or vector dimension")
        meta, = struct.unpack_from("<I", data, pos + width)
        if pos + width + 16 + meta != end:
            raise ValueError("invalid WAL frame")
        live.pop(key, None)
        if op == 1:
            live[key] = pos
            count += 1
        pos = end
    x = np.empty((len(live), dim), dtype=np.float32)
    for i, offset in enumerate(live.values()):
        x[i] = np.frombuffer(data, dtype="<f4", count=dim, offset=offset)
    if not np.isfinite(x).all():
        raise ValueError("nonfinite embedding")
    return x, count


def split(x):
    # Hold out an opening probe plus 128 distinct queries. Remove 128 real
    # rows below every fifth score for the two concurrent writing phases.
    norm = np.linalg.norm(x.astype(np.float64), axis=1)
    if not np.all(np.isfinite(norm) & (norm > 0)):
        raise ValueError("invalid embedding")
    unit = x / norm[:, None]
    _, first, counts = np.unique(x, axis=0, return_index=True, return_counts=True)
    rng = np.random.default_rng(20261223)
    unique = rng.permutation(np.sort(first[counts == 1]))
    probes = unique[:129]
    pool = np.setdiff1d(np.arange(len(x)), probes)
    scores = unit[probes] @ unit[pool].T
    cutoff = np.partition(scores, -5, axis=1)[:, -5]
    safe = pool[np.all(scores < cutoff[:, None] - 1e-4, axis=0)]
    changes = unique[np.isin(unique, safe)][:128]
    if len(changes) != 128:
        raise ValueError(f"insufficient stable inserts: {len(changes)}")
    base = np.setdiff1d(pool, changes)
    score = unit[probes] @ unit[base].T
    nearest = np.argsort(-score, axis=1, kind="stable")[:, :5]
    truth = [{str(i) for i in row[:5]} for row in nearest]
    return x[base], x[probes], truth, x[changes]


def record(i, v):
    return dict(id=str(i), vector=v.tolist(), metadata={"row": i})


def seed(binary, dest, base):
    dest.mkdir()
    with lab.serve(binary, dest, "2s", dim=base.shape[1]) as s:
        for i in range(0, len(base), 128):
            insert(s, lab.ACTIVE, [record(i+j, v) for j, v in enumerate(base[i:i+128])])
        wait_eviction(s, deadline=120)
    path = graph(dest, lab.ACTIVE)
    wal = path.with_name("meta.bin.wal")
    # Idle refresh starts at 64 KiB. Keep the original empty snapshot for tiny WALs.
    if wal.stat().st_size < 64 << 10:
        require(coverage(path) == 0, "unexpected tiny snapshot")
        return
    require(coverage(path) == wal.stat().st_size, "incomplete graph")
    snap = json.loads(path.read_bytes())
    require(len(snap["nodes"]) == len(base) and snap["wal_prefix_sha256"] == sha(wal), "bad prefix")


def opening(s, probe):
    path = graph(s.work, lab.ACTIVE)
    inode = path.stat().st_ino
    require(lab.inspect_server(s)["wals"] == 0, "unexpected open")
    ranks = []

    def search():
        result = s.post("search", collection=lab.ACTIVE, vector=probe.tolist(), k=5)
        ranks.append([row["id"] for row in result["results"]])

    initial = measure(s, search)
    wait_eviction(s, deadline=30)
    require(lab.inspect_server(s)["wals"] == 0, "not evicted")
    reopen = measure(s, search)
    require(ranks[0] == ranks[1] and len(set(ranks[1])) == 5, "reopen changed ranking")
    require(path.stat().st_ino == inode and lab.inspect_server(s)["wals"] == 1, "snapshot replaced")
    return dict(initial=initial, reopen=reopen)


def run(s, data):
    base, probes, truth, changes = data
    times = opening(s, probes[0])
    writes = [record(len(base)+j, v) for j, v in enumerate(changes)]
    readings = trial(s, (probes[1:].tolist(), truth[1:], writes), opened=True)
    return dict(**times, **readings)


def opening_controls(root, binaries, memory, shuffled=None):
    """SQLite-only latency checks below the workload size and above the group threshold."""
    from project_dense_cpu import arc, seed as seed_arc

    base, probes, _, _ = split(memory)
    rows = []
    for n in (32, 128, 65536):
        fixture = root / f"open-{n}"
        if n < 2048:
            seed(binaries["before"], fixture, base[:n])
            probe = probes[0]
        else:
            if shuffled is None:
                seed_arc(binaries["before"], fixture, n, ordered=True, shuffle=17)
            else:
                fixture = shuffled
            probe = arc(256, True)[0]
        path = graph(fixture, lab.ACTIVE)
        wal = path.with_name("meta.bin.wal")
        require(coverage(path) == (0 if n == 32 else wal.stat().st_size), "unexpected coverage")
        meta = dict(n=n, prefix=coverage(path), snapshot_sha=sha(path), wal_sha=sha(wal))
        for pair in range(12 if n < 2048 else 3):
            for mode in (("after", "before") if pair % 2 else ("before", "after")):
                with tempfile.TemporaryDirectory(dir=root) as tmp:
                    work = Path(tmp) / "copy"
                    shutil.copytree(fixture, work)
                    with lab.serve(binaries[mode], work, "1s", dim=len(probe)) as s:
                        stats = opening(s, probe)
                rows.append(dict(**meta, mode=mode, pair=pair+1, **stats))
                print(n, mode, stats["reopen"]["ms"], flush=True)
    return rows


def diagnostic(root):
    # Lab-only: bypass layout/coverage eligibility. Keep all correctness
    # checks, including the sequential fallback for broad candidate sets.
    origin = Path("internal/store/arena.go").resolve()
    src = origin.read_text()
    for old, new in [
        ("return a.compactBlocks > 0 && a.compactBlocks*2 >= len(a.balls[0])", "return false"),
        ("if a.totalVectors < 2048 || a.useBounds() {", "if a.totalVectors == 0 {"),
        ("return a.grouped*2 >= int(a.totalVectors)", "return true"),
    ]:
        require(src.count(old) == 1, "unexpected HNSW revision")
        src = src.replace(old, new)
    tmp = root / "forced.go"
    tmp.write_text(src)
    overlay = root / "forced.json"
    overlay.write_text(json.dumps({"Replace": {str(origin): str(tmp)}}))
    binary = root / "diagnostic"
    subprocess.run(["go", "build", "-overlay", overlay, "-o", binary, "./cmd/server"], check=True)
    return binary


MODELS = ["potion-code-16M", "embeddinggemma-300m", "embeddinggemma-2-q8_0"]


def compare(root, binaries, datasets, *, recheck=False, prepared=False, engines=None):
    result = dict(sha256={mode: sha(binary) for mode, binary in binaries.items()}, rows=[])
    for name, model, x in datasets:
        data = split(x)
        n, dim = data[0].shape
        source = root / name
        if not recheck and not prepared:
            seed(binaries["before"], source, data[0])
        path = graph(source, lab.ACTIVE)
        meta = dict(case=name, model=model, n=n, dim=dim, snapshot_sha=sha(path),
                    wal_sha=sha(path.with_name("meta.bin.wal")))
        reference = None
        engines = engines or (("pg",) if recheck else ("sqlite", "pg"))
        for engine in engines:
            for pair in range(6 if recheck else 3):
                order = ["before", "after"]
                if (pair + int(engine == "pg")) % 2:
                    order.reverse()
                if engine == "sqlite" and "diagnostic" in binaries:
                    order.insert(pair, "diagnostic")
                for mode in order:
                    binary = binaries[mode]
                    with tempfile.TemporaryDirectory(dir=root) as tmp:
                        work = Path(tmp) / "copy"
                        shutil.copytree(source, work)
                        db = lab.postgres(work, binary, dim=dim) if engine == "pg" else contextlib.nullcontext()
                        with db as dsn, lab.serve(binary, work, "1s", dsn, dim=dim) as s:
                            stats = run(s, data)
                    for phase in ("fresh", "repeat"):
                        window = stats[phase]
                        ranking = window.pop("ranking")
                        if reference is None:
                            reference = ranking
                        window.update(
                            order_changes=sum(r != ref for r, ref in zip(ranking, reference)),
                            set_changes=sum({i for _, i in r} != {i for _, i in ref}
                                            for r, ref in zip(ranking, reference)),
                            score_changes=sum([v for v, _ in r] != [v for v, _ in ref]
                                              for r, ref in zip(ranking, reference)),
                            ties=sum(len({v for v, _ in r}) < 5 for r in ranking),
                        )
                    result["rows"].append(dict(**meta, engine=engine, pair=pair+1, mode=mode, **stats))
                    print(name, engine, pair+1, mode, stats["fresh"]["hits"], stats["fresh"]["cpu_ms"],
                          stats["reopen"]["ms"], flush=True)
    return result


def code_vectors(model):
    from model2vec import StaticModel

    chunks = []
    for folder in ("internal", "pkg", "cmd"):
        for path in sorted(Path(folder).rglob("*.go")):
            if path.is_symlink() or path.name.endswith(("_test.go", ".pb.go")) or "testdata" in path.parts:
                continue
            lines = path.read_text().splitlines()
            for i in range(0, len(lines), 12):
                block = "\n".join(lines[i:i + 12]).strip()
                if len(block) >= 100:
                    chunks.append(block)
    encoder = StaticModel.from_pretrained(str(model))
    return encoder.encode(chunks)


def datasets(root, model):
    # Keep projects separate. Never pass customer metadata or IDs to the lab.
    chosen = {}
    for wal in sorted(root.glob("*/meta.bin.wal")):
        meta = wal.parent / "collection_meta.json"
        if wal.parent.is_symlink() or wal.is_symlink() or meta.is_symlink() or not meta.is_file():
            continue
        spec = json.loads(meta.read_bytes())
        name = spec["embedding_model"]
        dim = spec["embedding_dim"]
        if name not in MODELS or dim not in (256, 768) or spec["distance_metric"] != "cosine":
            continue
        if wal.parent.name.startswith("_memories_"):
            key = MODELS.index(name)
        elif name == MODELS[2]:
            key = 3
        else:
            continue
        x, _ = vectors(wal, dim)
        if key not in chosen or len(x) > len(chosen[key]):
            chosen[key] = x
    for i, name in enumerate(MODELS + [MODELS[2]]):
        yield f"set{i}", name, chosen[i]
    yield "code", MODELS[0], code_vectors(model)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "collections", "model", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--small", action="store_true", help="compare two stock builds without forcing groups")
    args = parser.parse_args()
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    lab.pgbin = args.pgbin.resolve(strict=True)
    require((lab.pgbin / "pg_ctl").is_file() and not args.output.exists(), "pgbin or output")
    require(shutil.disk_usage("/tmp").free > 3 * 2**30, "disk reserve")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-real-") as tmp:
        root = Path(tmp)
        if not args.small:
            binaries["diagnostic"] = diagnostic(root)
        cases = list(datasets(args.collections.resolve(strict=True), args.model.resolve(strict=True)))
        result = compare(root, binaries, cases)
        if args.small:
            result["opening_controls"] = opening_controls(root, binaries, cases[0][2])
            result["sqlite_recheck"] = compare(root, binaries, cases[2:3], recheck=True, engines=("sqlite",))
            result["pg_recheck"] = compare(root, binaries, cases[4:], recheck=True)
        else:
            result["pg_recheck"] = compare(root, binaries, cases[3:4], recheck=True)
        with args.output.open("x") as f:
            json.dump(result, f, indent=2)
            f.write("\n")
