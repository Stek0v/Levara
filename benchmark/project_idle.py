#!/usr/bin/env python3
"""Compare two local Levara servers on disposable SQLite fixtures (macOS)."""
import argparse
import base64
import contextlib
import ctypes
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import secrets
import signal
import shutil
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time

HOST = "127.0.0.1"
ACTIVE = "_memories_p0"
clock = time.monotonic
if sys.platform == "linux":
    libproc = None
    CLK_TCK = os.sysconf("SC_CLK_TCK")
    PAGE_SIZE = os.sysconf("SC_PAGE_SIZE")
else:
    timebase = (ctypes.c_uint32 * 2)()
    ctypes.CDLL(None).mach_timebase_info(ctypes.byref(timebase))
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True)


def usage(pid, children=False):
    if sys.platform == "linux":
        proc = Path("/proc") / str(pid)
        # comm can contain spaces and parentheses. After ')' fields start at 3.
        fields = (proc / "stat").read_bytes().rsplit(b")", 1)[1].split()
        # utime, stime and optionally waited-for children (cutime, cstime).
        ticks = sum(map(int, fields[11:15 if children else 13]))
        io = dict(line.split() for line in (proc / "io").read_text().splitlines())
        return dict(cpu_s=ticks / CLK_TCK, rss=int(fields[21]) * PAGE_SIZE,
                    read=int(io["read_bytes:"]), written=int(io["write_bytes:"]))
    # Darwin rusage_info_v2 starts with a 16-byte UUID.
    buf = (ctypes.c_uint64 * 20)()
    if libproc.proc_pid_rusage(pid, 2, ctypes.byref(buf)):
        raise OSError(ctypes.get_errno(), "proc_pid_rusage")
    ticks = buf[2] + buf[3] + (buf[12] + buf[13] if children else 0)
    return dict(cpu_s=ticks * timebase[0] / timebase[1] / 1e9, rss=buf[8], footprint=buf[9],
                read=buf[18], written=buf[19])


def port():
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        return sock.getsockname()[1]


def request(address, path, payload=None, session=""):
    conn = http.client.HTTPConnection(HOST, address, timeout=20)
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    if session:
        headers["Mcp-Session-Id"] = session
    try:
        conn.request("GET" if payload is None else "POST", path,
                     None if payload is None else json.dumps(payload), headers)
        res = conn.getresponse()
        data = res.read()
        if res.status != 200:
            raise RuntimeError((path, res.status, data[:256]))
        return data, res.headers.get("Mcp-Session-Id")
    finally:
        conn.close()


class Server:
    def crash(self):
        self.proc.kill()
        self.expected_exit = -signal.SIGKILL
        if self.proc.wait(10) != self.expected_exit:
            raise RuntimeError("expected SIGKILL")

    def post(self, path, **args):
        return json.loads(request(self.http, "/api/v1/" + path, args)[0])

    def tool(self, name, **args):
        payload = dict(jsonrpc="2.0", id=2, method="tools/call", params=dict(name=name, arguments=args))
        data = json.loads(request(self.http, "/mcp", payload, self.session)[0])
        if "error" in data or data["result"].get("isError"):
            raise RuntimeError(str(data)[:320])
        return data["result"]["content"][0]["text"]

    def connect(self):
        init = dict(jsonrpc="2.0", id=1, method="initialize",
                    params=dict(protocolVersion="2025-03-26", capabilities={},
                                clientInfo=dict(name="bench", version="1")))
        data, self.session = request(self.http, "/mcp", init)
        if not self.session or "result" not in json.loads(data):
            raise RuntimeError(data[:256])


@contextlib.contextmanager
def serve(binary, work, ttl=None, dsn=None, *, dim=256, procs=2, node_id="bench"):
    s = Server()
    s.work, s.http, s.prof, s.session = work, port(), port(), ""
    env = dict(PATH=os.environ["PATH"], HOME=str(work), TMPDIR=str(work), GOMAXPROCS=str(procs),
               DB_PROVIDER="sqlite", DB_PATH=str(work / "levara.db"),
               LEVARA_PPROF_ADDR=f"{HOST}:{s.prof}", LEVARA_MCP_TOOLSET="full",
               JWT_SECRET=secrets.token_hex(32), LEVARA_COGNIFY_RESUME="0", RATE_LIMIT_USER_MAX="100000")
    cmd = [binary, "-profile=standalone", "-standalone", f"-host={HOST}", f"-port={s.http}",
           f"-node-id={node_id}", "-grpc-port=0", "-shards=1", f"-dim={dim}", "-hnsw-snapshots",
           "-embed-keepalive-interval=0", "-mcp-audit-log=-", f"-data-dir={work / 'data'}"]
    s.dsn = dsn
    if dsn:
        env["DB_PROVIDER"] = "postgres"
        cmd.append("-pg-url=" + dsn)
    if ttl:
        cmd.append(f"-project-idle-timeout={ttl}")
    with (work / "log").open("w") as log:
        start = clock()
        proc = subprocess.Popen(cmd, cwd=work, env=env, stdout=log, stderr=log)
        s.pid, s.proc, s.expected_exit = proc.pid, proc, 0
        try:
            while proc.poll() is None and clock() - start < 90:
                try:
                    request(s.http, "/health")
                    break
                except ConnectionRefusedError:
                    time.sleep(.005)
            else:
                raise RuntimeError((work / "log").read_text()[-1600:])
            s.start_ms = (clock() - start) * 1000
            yield s
        finally:
            proc.terminate()
            try:
                code = proc.wait(90)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise
            if code != s.expected_exit:
                raise RuntimeError((work / "log").read_text()[-1400:])


def vector(i):
    v = [0] * 256
    v[i] = 1
    return v


def seed(binary, work, inactive):
    work.mkdir()
    rows = []
    with serve(binary, work) as s:
        for i in range(inactive + 1):
            project = f"p{i}"
            name = "_memories_" + project
            records, docs = [], []
            for j in range(256 if i == 0 else 1):
                key = f"marker{i}row{j}"
                value = f"project {project} record {key}"
                rows.append((key, key, value, project, int(j == 0)))
                meta = dict(text=value)
                records.append(dict(id=key, vector=vector(j), metadata=meta))
                docs.append(json.dumps(dict(op="put", i=key, t=value, m=json.dumps(meta))))
            result = s.post("batch_insert", collection=name, records=records)
            if result["inserted"] != len(records):
                raise RuntimeError(result)
            path = work / "data/bm25"
            path.mkdir(exist_ok=True)
            filename = base64.urlsafe_b64encode(name.encode()).decode().rstrip("=")
            (path / (filename + ".jsonl")).write_text("\n".join(docs) + "\n")
    with contextlib.closing(sqlite3.connect(work / "levara.db")) as db:
        db.executemany("""INSERT INTO memories(id,key,value,collection_name,is_pinned,room,hall,pin_priority)
                          VALUES(?,?,?,?,?,'memory','fact',8)""", rows)
        db.commit()


def inspect_server(s):
    request(s.prof, "/debug/pprof/heap?gc=1")
    metrics = dict(line.split() for line in request(s.http, "/metrics")[0].decode().splitlines()
                   if line.startswith(("go_memstats_heap_alloc_bytes ", "go_goroutines ",
                                       "process_cpu_seconds_total ", "go_gc_duration_seconds_count ")))
    files = subprocess.check_output(["lsof", "-nP", "-a", "-p", str(s.pid), "-Fnf"], text=True).splitlines()
    wals = [f for f in files if "/collections/" in f and f.endswith("meta.bin.wal")]
    query = "SELECT status,count(*) FROM memory_index_jobs GROUP BY status"
    if s.dsn:
        jobs = dict(row.split("|") for row in sql(s.dsn, query).splitlines())
    else:
        with contextlib.closing(sqlite3.connect(f"file:{s.work}/levara.db?mode=ro", uri=True)) as db:
            jobs = dict(db.execute(query))
    return dict(heap=int(float(metrics["go_memstats_heap_alloc_bytes"])),
                goroutines=int(metrics["go_goroutines"]), gc=int(metrics["go_gc_duration_seconds_count"]),
                fds=sum(f.startswith("f") and f[1:].isdigit() for f in files), wals=len(wals),
                cold_wals=sum(ACTIVE + "/" not in f for f in wals), jobs=jobs, **usage(s.pid))


def lexical(s):
    return s.tool("search", collection=ACTIVE, search_type="CHUNKS_LEXICAL",
                  search_query="marker0row0", top_k=5)


def sql(dsn, query):
    return subprocess.check_output([pgbin / "psql", "-XAt", "-v", "ON_ERROR_STOP=1", dsn],
                                   input=query, text=True).strip()


@contextlib.contextmanager
def postgres(work, binary, *, dim=256):
    pg = work / "pg"
    subprocess.run([pgbin / "initdb", "-D", pg, "-A", "trust", "-U", "bench",
                    "--no-locale", "-E", "UTF8"], check=True, stdout=subprocess.DEVNULL)
    ctl = [pgbin / "pg_ctl", "-D", pg, "-w", "-s"]
    subprocess.run([*ctl, "-l", work / "pglog", "-o",
                    f"-h '' -k {work} -p 54837 -B 2048", "start"], check=True)
    try:
        dsn = f"host={work} port=54837 user=bench dbname=postgres sslmode=disable"
        if not pg.samefile(sql(dsn, "SHOW data_directory")):
            raise RuntimeError("unexpected PostgreSQL instance")
        with serve(binary, work, "5m", dsn, dim=dim):
            pass
        with contextlib.closing(sqlite3.connect(work / "levara.db")) as db:
            rows = db.execute("SELECT id,key,value,collection_name,is_pinned,room,hall,pin_priority FROM memories")
            sql(dsn, "COPY memories(id,key,value,collection_name,is_pinned,room,hall,pin_priority) FROM STDIN;\n"
                + "".join("\t".join(map(str, row)) + "\n" for row in rows) + "\\.\n")
        yield dsn
    finally:
        subprocess.run([*ctl, "-m", "fast", "stop"], check=True)


def pg_cpu(s):
    if not s.dsn:
        return None
    pid = int((s.work / "pg/postmaster.pid").read_text().splitlines()[0])
    children = subprocess.check_output(["pgrep", "-P", str(pid)]).split()
    return usage(pid, children=True)["cpu_s"] + sum(usage(int(p))["cpu_s"] for p in children)


def snapshot_files(s):
    return {f.name: (f.stat().st_ino, f.stat().st_mtime_ns) for f in (s.work / "data/bm25").glob("*.jsonl")}


def elapsed(fn, *args):
    start = clock()
    fn(*args)
    return round(1000 * (clock() - start), 4)


def p95(fn, n=50):
    return sorted(elapsed(fn, i) for i in range(n))[math.ceil(.95 * n) - 1]


def wake(s, project):
    result = json.loads(s.tool("wake_up", max_tokens=300))
    if result["collection"] != project:
        raise RuntimeError(result)
    keys = [r["key"] for r in result.get("pinned") or []]
    if keys != (["marker0row0"] if project == "p0" else []):
        raise RuntimeError(keys)


def activate(s):
    response = s.post("search", collection=ACTIVE, vector=vector(0), top_k=5)
    if response["results"][0]["id"] != "marker0row0":
        raise RuntimeError(response)
    results = json.loads(lexical(s))["results"]
    if not results or any(r["id"] != "marker0row0" or r["collection"] != ACTIVE for r in results):
        raise RuntimeError(results)


def prepare(s):
    def attach(i):
        name = f"empty{i}"
        s.tool("set_context", collection=name)
        wake(s, name)

    result = dict(boot_ms=round(s.start_ms, 3), boot=inspect_server(s))
    s.connect()
    result["new_p95_ms"] = p95(attach)
    s.tool("set_context", collection="p0")
    result["cold_ms"] = elapsed(activate, s)
    result["warm_p95_ms"] = p95(lambda _: wake(s, "p0"))
    result["search_p95_ms"] = p95(lambda _: activate(s))
    result["active"] = inspect_server(s)
    return result


def measure(servers, seconds):
    for s, row in servers:
        s.files = snapshot_files(s)
        s.pg0 = pg_cpu(s)
        s.first = usage(s.pid)
        s.peak = s.first["rss"]
        s.start = clock()
    print("quiet start", time.strftime("%FT%TZ", time.gmtime()), flush=True)
    end = clock() + seconds
    while clock() < end:
        time.sleep(min(30, max(0, end - clock())))
        for s, row in servers:
            s.peak = max(s.peak, usage(s.pid)["rss"])
        if seconds >= 60:
            print("remaining", round(end - clock()), flush=True)
    for s, row in servers:
        last = usage(s.pid)
        duration = clock() - s.start
        row.update(seconds=round(duration, 3), cpu_pct=100 * (last["cpu_s"] - s.first["cpu_s"]) / duration,
                   pg_cpu_pct=100 * (pg_cpu(s) - s.pg0) / duration if s.dsn else None,
                   peak_rss=s.peak, idle_rss=last["rss"], disk_writes=last["written"] - s.first["written"],
                   disk_reads=last["read"] - s.first["read"])
    for s, row in servers:
        after = snapshot_files(s)
        row["bm25_changed"] = len(set(s.files.items()) - set(after.items()))
        row["evictions"] = [line.split("idle eviction: ")[-1] for line in
                            (s.work / "log").read_text().splitlines() if "idle eviction: " in line]
        row["idle"] = inspect_server(s)
        cpu = usage(s.pid)["cpu_s"]
        row["restore_ms"] = elapsed(activate, s)
        row["restore_cpu_ms"] = 1000 * (usage(s.pid)["cpu_s"] - cpu)
        row["restored"] = inspect_server(s)


def compare(args, root):
    fixture = root / "fixture"
    seed(args.baseline, fixture, 100)
    with contextlib.ExitStack() as stack:
        servers = []
        for engine in (["sqlite", "pg"] if pgbin else ["sqlite"]):
            for i in range(3):
                for arm in ("EA" if i % 2 == 0 else "AE"):
                    name = f"{engine}-{i+1}-{arm}"
                    work = root / name
                    shutil.copytree(fixture, work)
                    dsn = stack.enter_context(postgres(work, args.candidate)) if engine == "pg" else None
                    binary, ttl = (args.baseline, None) if arm == "E" else (args.candidate, "5m")
                    s = stack.enter_context(serve(binary, work, ttl, dsn))
                    row = dict(name=name, **prepare(s))
                    print(name, row["active"]["wals"], row["active"]["heap"], row["active"]["jobs"], flush=True)
                    servers.append((s, row))
        measure(servers, args.seconds)
        return [r for _, r in servers]


def snapshot(args, root):
    # Same WAL, different graph coverage. Only the disposable copy is changed.
    tail, full = root / "tail", root / "full"
    seed(args.baseline, tail, 100)
    shutil.copytree(tail, full)

    def graph(work):
        return work / "data/bench/collections" / ACTIVE / "hnsw.snapshot"

    graph(full).rename(graph(full).with_suffix(".initial"))
    with serve(args.baseline, full):
        pass  # Rebuild and publish the missing graph outside the measurement.
    rows = []
    for i in range(3):
        for fixture in ([tail, full] if i % 2 == 0 else [full, tail]):
            with tempfile.TemporaryDirectory(dir=root) as target:
                work = Path(target)
                shutil.copytree(fixture, work, dirs_exist_ok=True)
                wal = graph(work).with_name("meta.bin.wal").read_bytes()
                coverage = json.loads(graph(work).read_bytes())["wal_prefix_bytes"]
                with serve(args.candidate, work, "1s") as s:
                    row = dict(name=f"{fixture.name}-{i+1}-A", wal=len(wal), prefix=coverage,
                               wal_sha256=hashlib.sha256(wal).hexdigest(), **prepare(s))
                    measure([(s, row)], 2.2)
                    print(row["name"], coverage, row["restore_ms"], flush=True)
                    rows.append(row)
    return rows


def scale(args, root):
    rows = []
    for n in (1, 100, 500, 1000):
        with tempfile.TemporaryDirectory(dir=root) as tmp:
            fixture = Path(tmp) / "fixture"
            seed(args.baseline, fixture, n)
            for i in range(3):
                for arm in ("EA" if i % 2 == 0 else "AE"):
                    name = f"sqlite-{n}-{i+1}-{arm}"
                    binary, ttl = (args.baseline, None) if arm == "E" else (args.candidate, "2s")
                    with tempfile.TemporaryDirectory(dir=root) as target:
                        work = Path(target)
                        shutil.copytree(fixture, work, dirs_exist_ok=True)
                        cold = list((work / "data/bench/collections").glob("*/meta.bin"))
                        mtimes = {f: f.stat().st_mtime_ns for f in cold if f.parent.name != ACTIVE}
                        with serve(binary, work, ttl) as s:
                            row = dict(name=name, **prepare(s))
                            measure([(s, row)], 4.2)
                            row["cold_meta_changes"] = sum(f.stat().st_mtime_ns != m for f, m in mtimes.items())
                            print(name, row["active"]["wals"], row["idle"]["wals"],
                                  row["active"]["rss"], row["cold_meta_changes"], flush=True)
                            if arm == "A" and n == 100 and i == 0:
                                row["cycles"] = []
                                for _ in range(5):
                                    time.sleep(4.2)
                                    row["cycles"].append(inspect_server(s))
                                    activate(s)
                                new = dict(id="rollback", vector=vector(0), metadata=dict(text="rollback"))
                                s.post("insert", collection="rollback", **new)
                        if "cycles" in row:
                            with serve(args.candidate, work) as eager:
                                hits = eager.post("search", collection="rollback", vector=vector(0), top_k=1)
                                if hits["results"][0]["id"] != "rollback":
                                    raise RuntimeError(hits)
                                row["rollback"] = inspect_server(eager)["wals"]
                        rows.append(row)
    return rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--pgbin", type=Path)
    parser.add_argument("--seconds", type=int, default=1800)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--snapshot", action="store_true", help="compare HNSW coverage on SQLite")
    mode.add_argument("--scale", action="store_true", help="serial SQLite scale and rollback check")
    args = parser.parse_args()
    if (args.scale or args.snapshot) and args.pgbin:
        parser.error("short runs use SQLite only")
    pgbin = args.pgbin.resolve() if args.pgbin else None
    args.baseline = args.baseline.resolve(strict=True)
    args.candidate = args.candidate.resolve(strict=True)
    if args.seconds <= 0 or args.output.exists() or shutil.disk_usage("/tmp").free < 14 * 2**30:
        parser.error("require positive duration, a new output file and 14 GiB free")
    hashes = [hashlib.sha256(b.read_bytes()).hexdigest() for b in (args.baseline, args.candidate)]
    with tempfile.TemporaryDirectory(prefix="lev-idle-", dir="/tmp") as tmp:
        run = snapshot if args.snapshot else scale if args.scale else compare
        rows = run(args, Path(tmp))
        with args.output.open("x") as out:
            json.dump(dict(sha256=hashes, rows=rows), out, separators=(",", ":"))
            out.write("\n")
