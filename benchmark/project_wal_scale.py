#!/usr/bin/env python3
"""Measure concurrent project WALs on one local volume using private servers."""
import argparse
import concurrent.futures
import contextlib
import ctypes
import http.client
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import time

from project_wal_disk import pressure
from project_wal_multi import (Clients, coverage, datasets, events, graph, groups, insert, lab,
                               latency, measure, record, require, search, sha, vectors,
                               wait_eviction, workload)


def fixture(binary, root, names, base):
    root.mkdir()
    with lab.serve(binary, root, "5s", dim=base.shape[1]) as s:
        for name in names:
            insert(s, name, [record(f"{name}:{i}", v) for i, v in enumerate(base)])
        wait_eviction(s, deadline=90)
    hashes = {}
    for name in names:
        snap = graph(root, name)
        wal = snap.with_name("meta.bin.wal")
        require(coverage(snap) == wal.stat().st_size, "snapshot coverage")
        hashes[name] = [sha(snap), sha(wal)]
    return hashes


def metrics(values):
    return dict(**latency(values), count=len(values), max_ms=round(max(values), 4),
                over50=sum(t > 50 for t in values), over100=sum(t > 100 for t in values))


def project_changes(changes, p, oscillate, neighbor):
    if (neighbor and p == 0) or (oscillate and p >= 8):
        return changes[:24]
    return changes


def cpu_counters(pid):
    # Darwin rusage_info_v4. Some hosts do not expose hardware counters.
    buf = (ctypes.c_uint64 * 37)()
    if lab.libproc.proc_pid_rusage(pid, 4, ctypes.byref(buf)) or not (buf[31] and buf[32]):
        return None
    return buf[31], buf[32]  # ri_instructions, ri_cycles


def window(server, names, data, drive, trace, growth, oscillate=False, fall=False, paced=False, neighbor=False):
    _, probes, truth, changes = data
    probes = probes[1:].tolist()
    count = len(changes)
    ready = threading.Barrier(2*len(names)+1, timeout=30)

    # The first eight writers continue without a barrier. Start a burst after
    # all eight have passed each checkpoint, even if some are already ahead.
    second = 44 if fall else 40
    bursts = {8: threading.Event(), second: threading.Event()}
    progress = [0]*8
    lock = threading.Lock()
    ticks = [threading.Semaphore(0) for _ in names]

    def worker(p, read, payloads):
        spans = []
        replies = []
        path = "/api/v1/" + ("search" if read else "batch_insert")
        with contextlib.closing(http.client.HTTPConnection(lab.HOST, server.port, timeout=30)) as conn:
            conn.connect()
            ready.wait()
            for i, body in enumerate(payloads):
                due = start + i*.012
                if neighbor:
                    if p == 0:
                        # Offset the probes from the other writers' deadlines.
                        due = start + .060 + i*.125
                    elif paced:
                        due = start + i*.125
                    elif read:
                        require(ticks[p].acquire(timeout=30), "writer stalled")
                        due = lab.clock()
                    else:
                        due = lab.clock()
                        ticks[p].release()
                elif paced:
                    # Identical deadlines for both versions, independent of replies.
                    slot = i if p < 8 else (8 if i < 12 else second) + i % 12
                    due = start + slot * .125
                elif oscillate:
                    if read:
                        require(ticks[p].acquire(timeout=30), "writer stalled")
                    elif p >= 8 and i % 12 == 0:
                        require(bursts[8 if i == 0 else second].wait(30), "base writers stalled")
                    due = lab.clock()
                    if not read:
                        ticks[p].release()
                if (wait := due-lab.clock()) > 0:
                    time.sleep(wait)
                sent = lab.clock()
                conn.request("POST", path, body, {"Content-Type": "application/json"})
                response = conn.getresponse()
                replies.append(response.read())
                spans.append((due, sent, lab.clock()))
                require(response.status == 200, "HTTP error")
                if oscillate and not read and p < 8 and i+1 in bursts:
                    with lock:
                        progress[p] = i+1
                        if min(progress) >= i+1:
                            bursts[i+1].set()
        return spans, replies

    # Keep JSON encoding and decoding outside the timed interval, especially
    # with 32 Python threads competing for the interpreter.
    requests = []
    for p, name in enumerate(names):
        writes, reads = [], []
        for i, change in enumerate(project_changes(changes, p, oscillate, neighbor)):
            key = "add"+str(i) if growth and i%8 == 0 else change["id"]
            writes.append(json.dumps(dict(collection=name, records=[dict(change, id=name+":"+key)])).encode())
            reads.append(json.dumps(dict(collection=name, vector=probes[(2*i+p) % len(probes)], k=5)).encode())
        requests.extend((writes, reads))

    def execute():
        nonlocal start, epoch
        epoch = time.time_ns()
        start = lab.clock()
        ready.wait()
        results.extend(job.result() for job in jobs)

    results, start, epoch = [], None, None
    if trace:
        events(server)
    with concurrent.futures.ThreadPoolExecutor(2*len(names)) as pool:
        jobs = [pool.submit(worker, i//2, i%2, bodies) for i, bodies in enumerate(requests)]
        with drive as disk:
            first = cpu_counters(server.pid)
            stats = measure(server, execute)
            last = cpu_counters(server.pid)
            if first and last and last[0] > first[0] and last[1] > first[1]:
                stats.update(instructions=last[0]-first[0], cycles=last[1]-first[1])
    stats["drive"] = disk
    spans = [row for row, _ in results]
    writes, reads = spans[::2], spans[1::2]
    for p, name in enumerate(names):
        for raw in results[2*p][1]:
            result = json.loads(raw)
            require(result["inserted"] == 1 and result["failed"] == 0, "write failed")
        for i, raw in enumerate(results[2*p+1][1]):
            ids = [row["id"] for row in json.loads(raw)["results"]]
            expected = {name+":"+k for k in truth[(2*i+p) % len(probes)]}
            require(len(ids) == 5 and set(ids) == expected, "recall or project leak")
    if neighbor:
        side = stats["neighbor"] = {}
        for label, rows in (("read", reads), ("write", writes)):
            samples = [(end-sent)*1000 for _, sent, end in rows[0]]
            side[label] = metrics(samples)
            side[label+"_ms"] = [round(v, 6) for v in samples]
            side[label+"_due"] = metrics([(end-due)*1000 for due, _, end in rows[0]])
            if len(names) > 1:
                stats["busy_"+label] = metrics([(end-sent)*1000 for row in rows[1:] for _, sent, end in row])
        if len(names) > 1:
            lo, hi = max(w[0][1] for w in writes[1:]), min(w[-1][2] for w in writes[1:])
            side["overlap"] = sum(lo <= sent < hi for _, sent, _ in writes[0])
            side["read_overlap"] = sum(lo <= sent < hi for _, sent, _ in reads[0])
            require(side["overlap"] == side["read_overlap"] == len(writes[0]), "neighbor outside busy interval")
    elif oscillate:
        # Measure actual concurrent client lifetimes. Exclude staggered
        # arrivals/departures from phase stats, retain them in window totals.
        edges = [max(w[0][1] for w in writes[:8])]
        for j in (0, 12):
            begin = [w[j][1] for w in writes[8:]]
            end = [w[j+11][2] for w in writes[8:]]
            edges.extend((min(begin), max(begin), min(end), max(end)))
        edges.append(min(w[-1][2] for w in writes[:8]))
        stats["phases"] = []
        for n, a, b in zip((8, 16, 8, 16, 8), edges[::2], edges[1::2]):
            require(b > a, "incomplete writer overlap")
            phase = dict(projects=n, ms=round(1000*(b-a), 3))
            for label, rows in (("read", reads), ("write", writes)):
                # Attribute requests to the phase in which they start.
                times = [(end-sent)*1000 for row in rows for _, sent, end in row if a <= sent < b]
                require(times, "empty phase")
                phase[label] = metrics(times)
            stats["phases"].append(phase)
    else:
        common = min(w[-1][2] for w in writes) - max(w[0][1] for w in writes)
        stats["overlap_ms"] = round(common*1000, 3)
        require(common > .9*(count-1)*.012, "insufficient concurrent writing")
    total = sum(map(len, writes))
    stats["hits"] = 5*total
    for label, rows in (("read", reads), ("write", writes)):
        stats[label] = metrics([(end-sent)*1000 for row in rows for _, sent, end in row])
        stats[label+"_due"] = latency([(end-due)*1000 for row in rows for due, _, end in row])
    stats["project_p99"] = [latency([(c-b)*1000 for _, b, c in row])["p99_ms"] for row in writes]
    stats["last_write_ms"] = [round(1000*(row[-1][2]-start), 3) for row in writes]
    post_writes = []
    if fall:
        stats["fall"] = []
        for a, b in ((edges[4], edges[5]), (edges[8], edges[9])):
            block = {}
            for label, rows in (("read", reads), ("write", writes)):
                selected = []
                for p, row in enumerate(rows[:8]):
                    first = [i for i, (_, sent, _) in enumerate(row) if a <= sent < b][:8]
                    require(len(first) == 8, "short post-burst sample")
                    selected.extend((p, i) for i in first)
                block[label] = metrics([(rows[p][i][2]-rows[p][i][1])*1000 for p, i in selected])
                if label == "write":
                    post_writes.append(selected)
            stats["fall"].append(block)
    if trace:
        lines = events(server)
        for name, row in zip(names, writes):
            require(groups(lines, name, len(row))["groups"] == len(row), "missing sync")
        if oscillate:
            limits = [int(x[2]) for x in lines if x[1] == "limit"]
            stats["expansions"] = limits.count(3)
            stats["contractions"] = limits.count(2)
            require(stats["expansions"] == stats["contractions"] >= 2, "unbalanced WAL limit")
        if fall or neighbor:
            search = [int(x[3])/1e6 for x in lines if x[1] == "Search"]
            store = [list(map(int, x[3:])) for x in lines if x[1] == "read"]
            require(len(search) == len(store) == total, "missing search trace")
            stats["handler"] = metrics(search)
            if neighbor:
                for label in ("search", "batch_insert"):
                    elapsed = [int(x[3])/1e6 for x in lines if x[1:3] == ["access", "/api/v1/"+label]]
                    require(len(elapsed) == total, "missing access log trace: "+label)
                    stats["access_"+label] = metrics(elapsed)
            for label, ns in zip(("db_wait", "pending_wait", "graph_merge", "enrich"), zip(*store)):
                stats[label] = metrics([v/1e6 for v in ns])
            # One writer per WAL, one Sync per request, so ordinal within
            # each project pairs the client latency with the storage stages.
            stages = {}
            for p, name in enumerate(names):
                gate = [x for x in lines if x[1:3] == ["stage", name]]
                disk = [x for x in lines if x[1:3] == ["disk", name]]
                permits = [int(x[4])/1e6 for x in lines if x[1:3] == ["permit", name]]
                require(not permits or len(permits) == len(disk), "incomplete sync admission")
                require(len(gate) == len(disk) == len(writes[p]), "missing write trace")
                for i, (g, d) in enumerate(zip(gate, disk)):
                    _, sent, end = writes[p][i]
                    wait = permits[i] if permits else 0
                    stages[p, i] = dict(permit=wait, barrier=wait+int(d[5])/1e6, gate=int(g[3])/1e6, metadata=int(g[4])/1e6,
                                        flush=int(d[4])/1e6-wait, sync=int(d[5])/1e6, http=(end-sent)*1000)
            if neighbor:
                for key in ("gate", "metadata", "flush", "permit", "sync", "barrier"):
                    side[key] = metrics([stages[0, i][key] for i in range(len(writes[0]))])
            for block, keys in zip(stats.get("fall", []), post_writes):
                for key in ("gate", "metadata", "flush", "permit", "sync", "barrier"):
                    block[key] = metrics([stages[i][key] for i in keys])
            for key in ("gate", "metadata", "flush", "permit", "barrier"):
                stats[key] = metrics([x[key] for x in stages.values()])
            stats["worst_write"] = max(stages.values(), key=lambda x: x["http"])
            stats["worst_sync"] = max(stages.values(), key=lambda x: x["sync"])
        spans = [(int(x[3])+int(x[4]), int(x[5])) for x in lines if x[1] == "disk"]
        points = sorted(p for t, d in spans for p in ((t, 1), (t+d, -1)))
        peak = active = 0
        for _, change in points:
            active += change
            peak = max(peak, active)
        if neighbor:
            require(peak <= 2, "too many concurrent syncs")
            submitted = [int(x[2])/1e6 for x in lines if x[1] == "fullsync"]
            if submitted:
                stats["fullsync"] = metrics(submitted)
        if oscillate:
            permits = sum(x[1] == "permit" for x in lines)
            require(permits in (0, total), "missing sync admissions")
            require(peak <= (2 if permits else 3), "too many concurrent syncs")
            for phase, a, b in zip(stats["phases"], edges[::2], edges[1::2]):
                # Exclude the handoff itself when checking the steady limit.
                lo, hi = epoch+(a-start)*1e9+5e6, epoch+(b-start)*1e9-5e6
                phase["crossings"] = sum(x[1] == "limit" and lo <= int(x[3]) < hi for x in lines)
                require(lo < hi, "phase too short for tracing")
                samples = [lo] + [t for t, _ in spans if lo < t < hi]
                phase["sync_peak"] = max(sum(t <= at < t+d for t, d in spans) for at in samples)
                require(phase["sync_peak"] == (2 if permits or phase["projects"] == 8 else 3),
                        "unexpected sync peak in phase")
        # The final limiter runs before this buffered WAL flush.
        before_sync = [int(x[4])/1e6 for x in lines if x[1] == "disk"]
        stats.update(sync=metrics([d/1e6 for _, d in spans]), concurrent=peak,
                     before_sync=metrics(before_sync))
        require(len(spans) == total, "extra sync")
    return stats


def disk_totals(device):
    # macOS cumulative transfers and MiB, including unrelated disk activity.
    text = subprocess.check_output(["iostat", "-Id", "-c", "1", device], text=True)
    require(text.split()[0] == device, "unexpected iostat device")
    _, transfers, mb = text.splitlines()[-1].split()
    return int(transfers), float(mb)


def trial(binary, root, names, data, args, procs):
    work = root/"copy"
    shutil.copytree(root/"seed", work)
    cold = graph(work, "_memories_cold").parent
    def digest():
        return {p.name: sha(p) for p in cold.iterdir() if p.is_file()}
    initial = digest()
    for name in names:
        require(graph(work, name).with_name("meta.bin.wal").stat().st_dev == root.stat().st_dev, "volume")
    db = lab.postgres(work, binary, dim=args.dim) if args.engine == "pg" else contextlib.nullcontext()
    with db as dsn, lab.serve(binary, work, "5m", dsn, dim=args.dim, procs=procs) as s, contextlib.closing(Clients(s)) as client:
        require(lab.inspect_server(s)["wals"] == 0, "eager WAL")
        for name in names:
            require(set(search(client, name, data[1][1].tolist())) == {name+":"+k for k in data[2][0]}, "warm")
        require(lab.inspect_server(s)["wals"] == len(names), "WAL count")
        metadata = [graph(work, name).with_name("meta.bin") for name in names]
        initial_sizes = [f.stat().st_size for f in metadata]
        drive = pressure(args.driver.resolve(), root, args.workers)
        if args.device:
            transfers, mb = disk_totals(args.device)
        # Include the private PostgreSQL workers, outside the timed HTTP
        # section so enumerating server processes does not inflate Levara CPU.
        pg_start = lab.pg_cpu(s)
        stats = window(client, names, data, drive, args.trace, args.growth, args.oscillate, args.fall, args.paced, args.neighbor)
        if pg_start is not None:
            stats["pg_cpu_ms"] = round(1000 * (lab.pg_cpu(s) - pg_start), 3)
        if args.device:
            end, total = disk_totals(args.device)
            stats["volume"] = dict(device=args.device, transfers=end-transfers, mb=round(total-mb, 2))
        stats["appended_bytes"] = [f.stat().st_size-size for f, size in zip(metadata, initial_sizes)]
        require(lab.inspect_server(s)["wals"] == len(names), "eviction")
        for p, name in enumerate(names):
            changes = project_changes(data[3], p, args.oscillate, args.neighbor)
            for change in changes[-4:]:
                require(search(client, name, change["vector"])[0] == name+":"+change["id"], "latest")
    require(initial == digest(), "cold project changed")
    for p, name in enumerate(names):
        live, n = vectors(graph(work, name).with_name("meta.bin.wal"), args.dim)
        require(n == 128+len(project_changes(data[3], p, args.oscillate, args.neighbor)) and len(live) == 128+8*args.growth, "WAL replay")
    shutil.rmtree(work)
    return stats


def run(args):
    lab.pgbin = args.pgbin.resolve(strict=True)
    require(not args.output.exists() and args.pairs > 0, "arguments")
    require(not args.paced or args.fall or args.neighbor, "--paced requires --fall or --neighbor")
    require(not args.neighbor or (not (args.oscillate or args.fall or args.growth) and
            set(args.projects) <= {1, 16}), "use --neighbor with --projects 1 or 16")
    require(1 not in args.projects or args.neighbor, "one project is the neighbor control")
    if args.fall:
        args.oscillate = True
    require(not args.oscillate or (args.projects == [16] and not args.growth), "use --projects 16 without growth")
    cases = datasets(args.collections.resolve(strict=True), None)
    if args.dim == 768:
        next(cases)
    x = next(cases)[2]
    require(x.shape[1] == args.dim, "dimension")
    data = workload(x, 128)
    if args.fall or args.neighbor:
        # Keep eight observations per writer after both bursts, even if
        # individual writers finish at different times.
        data = (*data[:3], data[3] + data[3][:16])
    if args.change_metadata:
        for i, change in enumerate(data[3]):
            data[3][i] = dict(change, metadata={"row": 200+i})
    binaries = {k: getattr(args, k).resolve(strict=True) for k in ("before", "after")}
    if args.reference:
        binaries["reference"] = args.reference.resolve(strict=True)
    names = [f"_memories_p{i}" for i in range(max(args.projects))]
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-scale-") as tmp:
        root = Path(tmp)
        hashes = fixture(binaries["before"], root/"seed", names+["_memories_cold"], data[0])
        if args.trace:
            binaries = {k: v.parent/(k+"-diag")/"natural" for k, v in binaries.items()}
        rows = []
        for i in range(args.pairs):
            order = args.projects
            for n in order[i%len(order):] + order[:i%len(order)]:
                modes = list(binaries)
                if args.reference:
                    # Each order occurs once per six rounds.
                    shift = (i // 2) % 3
                    modes = modes[shift:] + modes[:shift]
                if (i + int(args.engine == "pg")) % 2:
                    modes.reverse()
                for mode in modes:
                    procs = 2 if mode == "reference" else args.pair_procs
                    r = trial(binaries[mode], root, names[:n], data, args, procs)
                    r["server_procs"] = procs
                    rows.append(dict(mode=mode, projects=n, pair=i+1, **r))
                    print(args.dim, n, i+1, mode, r["ms"], r["write"]["p99_ms"],
                          r["write"]["over100"], r.get("concurrent"), flush=True)
        with args.output.open("x") as f:
            json.dump(dict(engine=args.engine, dim=args.dim, growth=args.growth, trace=args.trace, oscillate=args.oscillate, fall=args.fall, paced=args.paced, neighbor=args.neighbor, change_metadata=args.change_metadata,
                           workers=args.workers, driver=sha(args.driver), fixture=hashes,
                           sha256={k: sha(v) for k, v in binaries.items()}, rows=rows), f, indent=2)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("before", "after", "pgbin", "collections", "driver", "output"):
        parser.add_argument(key, type=Path)
    parser.add_argument("--dim", type=int, choices=[256, 768], default=256)
    parser.add_argument("--engine", choices=["sqlite", "pg"], default="sqlite")
    parser.add_argument("--pairs", type=int, default=4)
    parser.add_argument("--workers", type=int, choices=[0, 4], default=4)
    parser.add_argument("--projects", nargs="+", type=int, choices=[1, 2, 4, 8, 16], default=[4, 8, 16])
    parser.add_argument("--trace", action="store_true")
    parser.add_argument("--device", help="macOS iostat device for whole-disk counters, e.g. disk0")
    parser.add_argument("--pair-procs", type=int, default=2, choices=(1, 2, 3, 4),
                        help="GOMAXPROCS for measured before/after servers only (reference stays at 2)")
    parser.add_argument("--reference", type=Path, help="additional control binary")
    parser.add_argument("--oscillate", action="store_true", help="two bursts of eight extra writers")
    parser.add_argument("--fall", action="store_true", help="longer waves with fixed post-burst samples")
    parser.add_argument("--paced", action="store_true", help="schedule eight reads and writes per second per active project with --fall")
    parser.add_argument("--change-metadata", action="store_true", help="change metadata on every replacement")
    parser.add_argument("--neighbor", action="store_true", help="probe one project at 8 reads and writes/s alone or beside 15 writers")
    parser.add_argument("--growth", action="store_true")
    run(parser.parse_args())
