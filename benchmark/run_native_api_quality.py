"""Run native API arms against one disposable authenticated SQLite/vector store."""
import argparse
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import secrets
import subprocess
import sys
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

import requests

from memory_owner_density import ENDPOINT, MODEL, serve
from native_api_judge_replay import proxy, write_json

ROOT = Path(__file__).resolve().parents[1]
READER = "qwen2.5:1.5b"
MODEL_SHA = "65ec06548149b04c096a120e4a6da9d4017ea809c91734ea5631e89f96ddc57b"


def checksum(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


class ModelCalls:
    def __init__(self):
        self.calls = []
        self.errors = []

    def dispatch(self, raw, forward):
        status, reply = forward(raw, False)
        self.calls.append({"request": raw.decode(), "response": reply.decode(), "http_status": status})
        return status, reply


def run_recorded(url, visible, session_path, raw_path, calls_path, recorder):
    # Use the same authenticated MCP/HTTP calls and raw artifact format as the normal runner.
    from benchmark import native_api_quality as qa

    corpus = json.loads(visible.read_bytes())
    session = json.loads(session_path.read_bytes())
    fingerprint = checksum(visible)
    if session["visible_sha256"] != fingerprint:
        raise ValueError("seed used a different corpus")
    rows, calls = [], {}
    for question in corpus["questions"]:
        start = len(recorder.calls)
        result = qa.run(url, {"questions": [question]}, session)
        rows.extend(result["rows"])
        calls[question["id"]] = recorder.calls[start:]
    if recorder.errors:
        raise RuntimeError(f"model capture failed: {recorder.errors}")
    write_json(raw_path, {**result, "rows": rows, "visible_sha256": fingerprint,
                          "runner_sha256": checksum(Path(qa.__file__))})
    write_json(calls_path, calls)


def evaluate(args):
    for url in (args.ollama, args.embed):
        if urlsplit(url).scheme != "http" or urlsplit(url).hostname not in {"127.0.0.1", "localhost", "::1"}:
            raise ValueError("expected local HTTP model endpoints")
    with requests.Session() as session:
        session.trust_env = False
        tags = session.get(args.ollama + "/api/tags", timeout=10)
        tags.raise_for_status()
        if not any(m["name"] == READER and m["digest"] == MODEL_SHA for m in tags.json()["models"]):
            raise ValueError("reader model differs from the frozen manifest")
        probe = session.post(args.embed, json={"model": args.embed_model, "input": ["native API preflight"]}, timeout=120)
        probe.raise_for_status()
        if len(probe.json()["data"][0]["embedding"]) != 768:
            raise ValueError("native API fixture needs 768-dimensional embeddings")
    out = args.output.resolve()
    out.mkdir(exist_ok=False, parents=True)

    def command(*argv):
        subprocess.run([sys.executable, "-m", "benchmark.native_api_quality", *argv], check=True, cwd=ROOT)

    arms = [("default", args.candidate, "0"), ("structured", args.candidate, "1")]
    if args.property_check:
        arms.append(("property", args.candidate, "property"))
    if args.reader_ablation:
        arms.extend((mode, args.candidate, mode) for mode in ("spans", "status", "status-spans"))
        sys.path.insert(0, str(ROOT))  # Import the package-scoped native API runner when invoked as a script.
    if args.baseline:
        arms.insert(0, ("baseline", args.baseline, "0"))
    visible, gold = args.dataset / "visible.json", args.dataset / "gold.json"
    manifest = {"model": READER, "model_sha256": MODEL_SHA, "embed_model": args.embed_model,
                "embed_endpoint": args.embed, "llm_endpoint": args.ollama, "visible_sha256": checksum(visible),
                "binaries": {name: checksum(binary) for name, binary, _ in arms}}
    (out / "runtime.json").write_text(json.dumps(manifest, indent=2) + "\n")
    with TemporaryDirectory(prefix="levara-native-quality-") as work:
        directory = Path(work)
        secret = secrets.token_urlsafe(48)
        session_path = directory / "session.json"
        for phase, binary, enabled in arms:
            with ExitStack() as stack:
                endpoint = args.ollama + "/v1"
                if args.reader_ablation:
                    local_session = stack.enter_context(requests.Session())
                    local_session.trust_env = False
                    recorder = ModelCalls()
                    endpoint = stack.enter_context(proxy(recorder, local_session, args.ollama, args.ollama))
                env = {"LLM_PROVIDER": "openai", "LLM_ENDPOINT": endpoint, "LLM_MODEL": READER,
                       "LEVARA_RAG_ANSWER_CONTRACT": enabled, "LEVARA_RAG_ABSTAIN_THRESHOLD": "0"}
                url = stack.enter_context(serve(binary.resolve(), directory, args.port, secret, phase, args.embed,
                                          snapshots=True, embed_model=args.embed_model, service_env=env))
                if not session_path.exists():
                    command("seed", "--visible", visible, "--url", url, "--session", session_path)
                raw_path = out / (phase + ".json")
                if args.reader_ablation:
                    run_recorded(url, visible, session_path, raw_path, out / (phase + "-calls.json"), recorder)
                else:
                    command("run", "--visible", visible, "--url", url, "--session", session_path, "--output", raw_path)
                if phase == arms[-1][0]:
                    subprocess.run([sys.executable, "-m", "benchmark.native_api_revocation", "--url", url,
                                    "--output", out / "revocation.json"], check=True, cwd=ROOT)
    for arm, _, _ in arms:
        command("score", "--visible", visible, "--gold", gold, "--raw", out / (arm + ".json"), "--output", out / (arm + "-score.json"))
    reference = arms[0][0]
    for arm, _, _ in arms[1:]:
        command("compare", "--before", out / (reference + "-score.json"), "--after", out / (arm + "-score.json"),
                "--output", out / (reference + "-vs-" + arm + ".json"))
        if args.reader_ablation:
            changes = json.loads((out / (reference + "-vs-" + arm + ".json")).read_bytes())["changes"]
            if any(changes[key] for key in ("changed_mcp_context", "changed_http_context", "different_or_unverified_model_packets")):
                raise ValueError(f"retrieved packet differs between {reference} and {arm}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("candidate", "output"):
        parser.add_argument("--" + flag, type=Path, required=True)
    parser.add_argument("--baseline", type=Path, help="Optional previous executable to measure on the same store")
    parser.add_argument("--reader-ablation", action="store_true",
                        help="Compare selected citations and status classification on identical retrieval packets")
    parser.add_argument("--property-check", action="store_true", help="Also verify whether each cited quote supports the requested property")
    parser.add_argument("--dataset", type=Path, default=ROOT / "benchmark/native_api_quality_data")
    parser.add_argument("--ollama", default="http://127.0.0.1:18629")
    parser.add_argument("--embed", default=ENDPOINT)
    parser.add_argument("--embed-model", default=MODEL)
    parser.add_argument("--port", type=int, default=18632)
    evaluate(parser.parse_args())
