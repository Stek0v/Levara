"""Time authenticated retrieval and end-to-end answers on one disposable store, in ABBA order."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from math import ceil
from pathlib import Path
import secrets
import sys
from tempfile import TemporaryDirectory
from time import monotonic

from memory_owner_density import ENDPOINT, serve
from run_native_api_quality import checksum
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from benchmark import native_api_quality as qa


def measure(url, visible, session, strategy, clients, rounds, reference):
    questions = visible["questions"] * rounds

    def request(q):
        token = session["users"][q["owner"]]["token"]
        start = monotonic()
        try:
            body = qa.api(url, "/api/v1/search/text", {
                "collection": "entities", "query_type": strategy, "query_text": q["text"],
                "top_k": 5, "strict_grounded": True,
            }, token)
        except (RuntimeError, OSError) as exc:
            return {"id": q["id"], "ms": (monotonic() - start) * 1000, "error": str(exc)}
        ms = (monotonic() - start) * 1000
        chunks = body if strategy == "CHUNKS" else body["chunks"]
        ids = [chunk["id"] for chunk in chunks]
        if not ids or len(ids) != len(set(ids)):
            raise ValueError(f"Invalid {strategy} response for {q['id']}")
        if strategy == "RAG_COMPLETION" and (not body.get("answer") or body.get("abstain_reason") == "generation_unavailable"):
            return {"id": q["id"], "ms": ms, "source_ids": ids,
                    "error": "HTTP 200: " + (body.get("abstain_reason") or "empty_reader_response")}
        return {"id": q["id"], "ms": ms, "source_ids": ids}

    start = monotonic()
    with ThreadPoolExecutor(max_workers=clients) as pool:
        samples = list(pool.map(request, questions))
    elapsed = monotonic() - start
    successful = [row for row in samples if "error" not in row]
    for row in successful:
        key = (strategy, row["id"])
        if reference.setdefault(key, row["source_ids"]) != row["source_ids"]:
            raise ValueError(f"Source order changed for {key}")
    times = sorted(row["ms"] for row in successful)
    return {"strategy": strategy, "clients": clients, "samples": samples,
            "errors": len(samples) - len(successful),
            "p95_ms": times[ceil(.95 * len(times)) - 1] if times else None,
            "successful_requests_per_sec": len(successful) / elapsed}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--candidate", type=Path, required=True)
    p.add_argument("--visible", type=Path, default=qa.DATA / "visible.json")
    p.add_argument("--models", nargs=2, required=True)
    p.add_argument("--ollama", default="http://127.0.0.1:18629")
    p.add_argument("--port", type=int, default=18641)
    p.add_argument("--output", type=Path, required=True)
    args = p.parse_args()
    qa.validate_url(args.ollama)
    tags = {m["name"]: m["digest"] for m in qa.api(args.ollama, "/api/tags")["models"]}
    manifest = {m: tags[m] for m in args.models}
    visible = json.loads(args.visible.read_bytes())
    results = []
    reference = {}
    session = None
    models = list(args.models)
    with TemporaryDirectory(prefix="levara-reader-load-") as tmp:
        secret = secrets.token_urlsafe(48)
        for i, model in enumerate(models + models[::-1]):
            env = {"LLM_PROVIDER": "openai", "LLM_ENDPOINT": args.ollama + "/v1", "LLM_MODEL": model,
                   "LEVARA_RAG_ANSWER_CONTRACT": "0", "LEVARA_RAG_ABSTAIN_THRESHOLD": "0"}
            with serve(args.candidate.resolve(), Path(tmp), args.port, secret, f"load-{i}", ENDPOINT,
                       snapshots=True, service_env=env) as url:
                if session is None:
                    session = qa.seed(url, visible)
                for strategy in ("CHUNKS", "RAG_COMPLETION"):
                    # Warm the query path and the actual model before timing.
                    warm = measure(url, {"questions": visible["questions"][:1]}, session, strategy, 1, 1, reference)
                    if warm["errors"]:
                        raise RuntimeError(f"Warm-up failed: {warm['samples']}")
                    for clients in ((1, 4) if i < 2 else (4, 1)):
                        result = measure(url, visible, session, strategy, clients, 3, reference)
                        results.append({"phase": i, "model": model, **result})
                        print(i, model, strategy, clients, result["p95_ms"], result["errors"], flush=True)
    with args.output.open("x") as f:
        json.dump({"models": manifest, "binary_sha256": checksum(args.candidate),
                   "visible_sha256": checksum(args.visible), "load_runner_sha256": checksum(Path(__file__)),
                   "rounds": results}, f, indent=1)
        f.write("\n")


if __name__ == "__main__":
    main()
