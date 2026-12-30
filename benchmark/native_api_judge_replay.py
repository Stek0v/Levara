"""Record a local structured reader once and replay its exact replies through two live Go verifiers.

Run as a script with --help. Only synthetic visible fixtures are needed for inference.
Score the resulting reader/current/independent.json separately with benchmark.native_api_quality.
"""
import argparse
from contextlib import contextmanager
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import re
import secrets
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Thread
from urllib.parse import urlsplit

import requests


def write_json(path, obj):
    with path.open("x") as out:
        json.dump(obj, out, indent=2, ensure_ascii=False)
        out.write("\n")


def local(url):
    parsed = urlsplit(url)
    if (parsed.scheme != "http" or parsed.hostname not in {"127.0.0.1", "::1", "localhost"}
            or parsed.username or parsed.password or parsed.query or parsed.fragment):
        raise ValueError("expected a local HTTP endpoint")
    return url.rstrip("/")


class Replay:
    def __init__(self, questions, drafts, current, reader, judge, arm):
        self.questions = questions
        if len({q["id"] for q in questions}) != len(questions):
            raise ValueError("fixture needs distinct IDs")
        self.arm, self.reader, self.judge = arm, reader, judge
        self.drafts, self.current = drafts, current
        self.seen, self.reviews = [], {}
        self.errors = []

    def dispatch(self, raw, forward):
        body = json.loads(raw)
        kind = body["response_format"]["json_schema"]["name"]
        content = body["messages"][-1]["content"]
        if kind == "rag_answer":
            question = content.rsplit("\n\nQuestion: ", 1)[1]
            expected = self.questions[len(self.seen)]
            key = expected["id"]
            if question != expected["text"]:
                raise ValueError(f"reader question out of order at {key}")
            self.seen.append(key)
            if self.arm == "reader" and key not in self.drafts:
                status, reply = forward(raw, False)
                self.drafts[key] = {"request": raw.decode(), "response": reply.decode(), "http_status": status}
                return status, reply
            draft = self.drafts[key]
            if raw != draft["request"].encode():
                raise ValueError(f"reader request changed for {key}")
            return draft["http_status"], draft["response"].encode()
        if kind != "rag_property_review" or self.arm == "reader":
            raise ValueError("unexpected model operation")
        if not self.seen:
            raise ValueError("verification before reader")
        key = self.seen[-1]
        if (json.loads(content)["question"] != self.questions[len(self.seen)-1]["text"]
                or key in self.reviews or body["model"] != self.reader):
            raise ValueError(f"unpaired verification for {key}")
        upstream = raw
        independent = self.arm == "independent"
        if independent:
            if raw != self.current[key]["request"].encode():
                raise ValueError(f"verifier request changed for {key}")
            model_field = rb'("model"\s*:\s*)' + re.escape(json.dumps(self.reader).encode())
            upstream, replaced = re.subn(model_field, lambda m: m[1] + json.dumps(self.judge).encode(), raw)
            if replaced != 1 or json.loads(upstream) != {**body, "model": self.judge}:
                raise ValueError("could not substitute only the model identifier")
        status, reply = forward(upstream, independent)
        self.reviews[key] = {"request": raw.decode(), "upstream_request": upstream.decode(),
                             "response": reply.decode(), "http_status": status}
        return status, reply


@contextmanager
def proxy(replay, session, reader_url, judge_url):
    def forward(data, independent):
        base = judge_url if independent else reader_url
        resp = session.post(base + "/v1/chat/completions", data=data, headers={"Content-Type": "application/json"},
                            timeout=160, allow_redirects=False)
        return resp.status_code, resp.content

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            if self.path != "/v1/chat/completions":
                self.send_error(404)
                return
            try:
                status, reply = replay.dispatch(self.rfile.read(int(self.headers["Content-Length"])), forward)
            except Exception as exc:
                replay.errors.append(str(exc))
                self.send_error(502)
                return
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(reply)

        def log_message(self, fmt, *args):
            pass

    with HTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1"
        finally:
            server.shutdown()
            thread.join()


def evaluate(args):
    from run_native_api_quality import ENDPOINT, MODEL, MODEL_SHA, READER, ROOT, checksum, serve

    ollama, judge_url = local(args.ollama), local(args.judge_ollama or args.ollama)
    embed = local(args.embed or ENDPOINT)
    embed_model = args.embed_model or MODEL
    visible = args.visible.resolve()
    questions = json.loads(visible.read_bytes())["questions"]
    order = [q["id"] for q in questions]
    binary = args.candidate.resolve()
    with requests.Session() as session, TemporaryDirectory(prefix="levara-judge-replay-") as tmp:
        session.trust_env = False
        models = {}
        checks = [(READER, ollama)]
        if not args.capture_only:
            if not args.judge or args.judge == READER:
                raise ValueError("select a distinct --judge model")
            checks.append((args.judge, judge_url))
        for model, url in checks:
            response = session.get(url + "/api/tags", timeout=10, allow_redirects=False)
            response.raise_for_status()
            models[model] = next(m["digest"] for m in response.json()["models"] if m["name"] == model)
        if models[READER] != MODEL_SHA or (not args.capture_only and models[args.judge] == MODEL_SHA):
            raise ValueError("expected pinned reader and distinct judge model")
        response = session.post(embed, json={"model": embed_model, "input": ["judge replay preflight"]},
                                timeout=120, allow_redirects=False)
        response.raise_for_status()
        if len(response.json()["data"][0]["embedding"]) != 768:
            raise ValueError("expected 768-dimensional embeddings")
        out = args.output.resolve()
        out.mkdir(parents=True, exist_ok=False)
        write_json(out / "runtime.json", {"models": models, "embed_model": embed_model, "embed": embed,
                   "reader_url": ollama, "judge_url": judge_url, "binary_sha256": checksum(binary),
                   "visible_sha256": checksum(visible), "driver_sha256": checksum(Path(__file__))})
        work = Path(tmp)
        secret = secrets.token_urlsafe(48)
        drafts = json.loads(args.from_drafts.read_bytes()) if args.from_drafts else {}
        if args.from_drafts and set(drafts) != set(order):
            raise ValueError("recorded drafts do not cover the entire cohort")
        current = {}
        inventory = {}
        arms = ["reader"] if args.capture_only else ["reader", "current", "independent"]
        for arm in arms + (["default"] if args.default_control else []):
            r = Replay(questions, drafts, current, READER, args.judge, arm)
            with proxy(r, session, ollama, judge_url) as address:
                mode = {"reader": "1", "default": "0"}.get(arm, "property")
                env = {"LLM_PROVIDER": "openai", "LLM_ENDPOINT": ollama + "/v1" if arm == "default" else address,
                       "LLM_MODEL": READER, "LEVARA_RAG_ANSWER_CONTRACT": mode, "LEVARA_RAG_ABSTAIN_THRESHOLD": "0"}
                with serve(binary, work, args.port, secret, arm, embed, snapshots=True,
                           embed_model=embed_model, service_env=env) as url:
                    cmd = [sys.executable, "-m", "benchmark.native_api_quality"]
                    common = ["--visible", visible, "--url", url, "--session", work / "session.json"]
                    if arm == "reader":
                        subprocess.run([*cmd, "seed", *common], check=True, cwd=ROOT)
                    raw = out / (arm + ".json")
                    subprocess.run([*cmd, "run", *common, "--output", raw], check=True, cwd=ROOT)
            rows = json.loads(raw.read_bytes())["rows"]
            if r.errors or [x["id"] for x in rows] != order or (arm != "default" and r.seen != order):
                raise ValueError(f"{arm}: incomplete or changed requests: {r.errors}")
            packets = {row["id"]: row["http"]["body"]["evidence_ids"] for row in rows}
            if arm == "reader":
                inventory = packets
                write_json(out / "drafts.json", drafts)
                eligible = {row["id"] for row in rows if row["http"]["body"]["answer_status"] in ("answer", "unknown", "conflict")}
            elif inventory != packets:
                raise ValueError(f"{arm}: physical evidence or order changed")
            if arm in ("current", "independent"):
                if set(r.reviews) != eligible:
                    raise ValueError(f"{arm}: missed or extra verifier calls")
                write_json(out / (arm + "-calls.json"), r.reviews)
                if arm == "current":
                    current = r.reviews
            print(f"{arm}: {len(rows)} rows, {len(r.reviews)} verifier calls", flush=True)
        print("Frozen drafts SHA256", sha256((out / "drafts.json").read_bytes()).hexdigest(), flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    for k in ["candidate", "visible", "output"]:
        p.add_argument("--" + k, type=Path, required=True)
    p.add_argument("--judge", help="Exact independent model tag in local Ollama")
    p.add_argument("--capture-only", action="store_true", help="Record reader before offline judge pairing")
    p.add_argument("--ollama", default="http://127.0.0.1:18629")
    p.add_argument("--judge-ollama", help="Alternate local Ollama endpoint hosting --judge")
    p.add_argument("--embed")
    p.add_argument("--embed-model")
    p.add_argument("--port", type=int, default=18632)
    p.add_argument("--default-control", action="store_true")
    p.add_argument("--from-drafts", type=Path, help="Replay an earlier drafts.json through all three arms")
    evaluate(p.parse_args())
