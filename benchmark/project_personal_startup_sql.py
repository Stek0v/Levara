"""Count database/sql requests (including failed DDL attempts) during Personal startup in a disposable build."""

import argparse
from collections import Counter
import json
import re
from pathlib import Path
import subprocess
import tempfile

from project_personal_integrity import call, digest, personal, registry, require


# ncruces SQLITE_TRACE_STMT skips direct sqlite3_exec calls, e.g. CREATE TABLE.
# Count database/sql requests instead. A multi-statement Exec counts once.
TRACE = """
func startupSQL(query string) {
    phase := "serve"
    if os.Getenv("LEVARA_PERSONAL_INIT") == "1" { phase = "prepare" }
    kind := "other"
    if fields := strings.Fields(query); len(fields) > 0 {
        switch op := strings.ToUpper(fields[0]); op {
        case "SELECT", "PRAGMA", "CREATE", "ALTER", "DROP", "UPDATE", "INSERT", "DELETE", "BEGIN", "COMMIT", "ROLLBACK":
            kind = op
        }
    }
    log.Print("STARTUP_SQL ", phase, " ", kind)
}
"""


def build(opts, tmp):
    goroot = subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()
    src = Path(goroot) / "src/database/sql/sql.go"
    sql = src.read_text().replace("import (", 'import ("log"; "os"; "strings";', 1)
    for method, query in [
        ("db *DB) execDC", "query"),
        ("db *DB) queryDC", "query"),
        ("s *Stmt) ExecContext", "s.query"),
        ("s *Stmt) QueryContext", "s.query"),
    ]:
        sql, n = re.subn(
            r"func \(" + re.escape(method) + r"\([^\n]*\{",
            lambda m: m[0] + "\n startupSQL(" + query + ")",
            sql,
        )
        require(n == 1, method)
    extra = tmp / "sql.go"
    extra.write_text(sql + TRACE)
    files = {str(src): str(extra)}
    if opts.baseline:
        for folder in ("cmd/server", "internal/http", "pkg/memoryindex"):
            current = Path(folder).resolve()
            original = opts.baseline.resolve() / folder
            require(original.is_dir(), original)
            for path in [*current.glob("*.go"), *original.glob("*.go")]:
                old = original / path.name
                files[str(current / path.name)] = str(old) if old.exists() else ""
    overlay = tmp / "overlay.json"
    overlay.write_text(json.dumps({"Replace": files}))
    subprocess.run(
        ["go", "build", "-overlay", overlay, "-o", opts.binary, "./cmd/server"],
        check=True,
    )


def run(binary, root):
    state, project, log = root / "state", root / "project", root / "log"
    project.mkdir()
    report = dict(sha256=digest(binary.read_bytes()))
    with registry(binary, state):
        for phase in ("create", "reopen"):
            start = log.stat().st_size
            with personal(state, project=str(project)) as sock:
                ready = log.stat().st_size
                call(sock, "wake_up", collection="local", max_tokens=300)
                data = log.read_bytes()
                stages = dict(prepare=Counter(), serve=Counter(), wake=Counter())
                for chunk, wake in [(data[start:ready], False), (data[ready:], True)]:
                    for line in chunk.splitlines():
                        if b"STARTUP_SQL " in line:
                            stage, kind = (
                                line.split(b"STARTUP_SQL ")[1].decode().split()
                            )
                            stages["wake" if wake else stage][kind] += 1
                require(bool(stages["prepare"]) == (phase == "create"), stages)
                require(stages["serve"] and stages["wake"], stages)
                report[phase] = dict(
                    total=sum(s.total() for s in stages.values()), **stages
                )
    return report


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    compile_cmd = commands.add_parser("build")
    compile_cmd.add_argument("binary", type=Path)
    compile_cmd.add_argument("--baseline", type=Path)
    probe = commands.add_parser("run")
    probe.add_argument("binary", type=Path)
    probe.add_argument("work", type=Path)
    opts = parser.parse_args()
    if opts.action == "build":
        require(not opts.binary.exists(), "use a fresh output path")
        with tempfile.TemporaryDirectory() as tmp:
            build(opts, Path(tmp))
    else:
        with tempfile.TemporaryDirectory(dir=opts.work.resolve()) as tmp:
            print(json.dumps(run(opts.binary.resolve(), Path(tmp)), indent=2))
