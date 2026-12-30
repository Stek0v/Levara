"""Check all Personal core tools over stdio or sample the quiescent worker."""

import argparse
import base64
import json
from pathlib import Path
import subprocess
import tempfile
import time

from project_personal_integrity import personal, registry, listing, call, tools, request
from project_personal import rpc, stop, pins, require
from project_idle import usage


def check(binary, root, args):
    p = root / "p"
    p.mkdir()
    s = root / "s"
    with registry(binary, s):
        if args.contract:
            # Seed a document snapshot only while the project is closed.
            with personal(s, project=str(p)):
                pass
            folder = p / ".levara/data/bm25"
            folder.mkdir(exist_ok=True)
            index = base64.urlsafe_b64encode(b"local").decode().rstrip("=")
            (folder / (index + ".jsonl")).write_text(
                json.dumps(dict(op="put", i="doc1", t="garden", m="{}")) + "\n"
            )
        with personal(s, project=str(p)) as sock:
            if not args.contract:
                call(sock, "wake_up", max_tokens=300)
                pid = next(iter(listing(s).values()))["pid"]
                time.sleep(2)
                samples = [usage(pid)]
                for _ in range(3):
                    time.sleep(args.seconds)
                    samples.append(usage(pid))
                return samples
            methods = tools(sock)
            require(len(methods) == 13, methods)
            with subprocess.Popen(
                [binary, "personal", "mcp", "-state", s, "-project", p],
                cwd=root,
                env={"HOME": str(root)},
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                text=True,
            ) as b:
                seen = set()

                def use(name, **args):
                    seen.add(name)
                    return rpc(b, "tools/call", name=name, arguments=args).get(
                        "structuredContent"
                    )

                try:
                    rpc(
                        b,
                        "initialize",
                        protocolVersion="2025-03-26",
                        capabilities={},
                        clientInfo=dict(name="lab", version="1"),
                    )
                    require(
                        {t["name"] for t in rpc(b, "tools/list")["tools"]} == methods,
                        "tool mismatch",
                    )
                    use("set_context", collection="local")
                    use("get_project_context", collection="local")
                    use("levara_instructions")
                    use("doctor")
                    use(
                        "save_memory",
                        collection="local",
                        key="a",
                        value="garden",
                        room="memory",
                        hall="fact",
                    )
                    use("pin_memory", collection="local", key="a", priority=5)
                    pins(b, ["garden"])
                    seen.add("wake_up")
                    use("unpin_memory", collection="local", key="a")
                    pins(b, [])
                    use("recall_memory", collection="local", query="garden")
                    (row,) = use("list_memories", collection="local")["memories"]
                    changed = use(
                        "supersede_memory",
                        old_memory_id=row["id"],
                        new_value="new garden",
                        reason="test",
                    )
                    use("delete_memory", memory_id=changed["new_memory_id"])
                    hit = use(
                        "search",
                        collection="local",
                        search_type="BM25",
                        search_query="garden",
                    )
                    require(
                        hit["search_type"] == "CHUNKS_LEXICAL"
                        and [v["id"] for v in hit["results"]] == ["doc1"],
                        hit,
                    )
                    require(seen == methods, seen)
                finally:
                    stop(b)
            if not args.baseline:
                require(
                    not (p / ".levara/data/llm_cache.jsonl").exists(),
                    "unused LLM cache",
                )
                for path in [
                    "/metrics",
                    "/cluster/state",
                    "/api/v1/cache/stats",
                    "/api/v1/datasets",
                    "/health/details",
                ]:
                    try:
                        request(sock, path)
                    except RuntimeError as err:
                        require(err.args[0][:2] == (path, 404), err)
                    else:
                        raise RuntimeError(path)
            return sorted(seen)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("work", type=Path)
    parser.add_argument(
        "--contract",
        action="store_true",
        help="check stdio and private endpoints instead of timing",
    )
    parser.add_argument(
        "--baseline", action="store_true", help="allow old HTTP routes and LLM cache"
    )
    parser.add_argument(
        "--seconds", type=int, default=30, help="length of each of three idle windows"
    )
    args = parser.parse_args()
    require(args.seconds > 0, "invalid interval")
    with tempfile.TemporaryDirectory(dir=args.work.resolve()) as d:
        print(json.dumps(check(args.binary.resolve(), Path(d), args)))
