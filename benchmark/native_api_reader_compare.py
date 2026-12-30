"""Freeze native default-reader inputs and replay them with only the model tag changed."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import re
import secrets
import sys
from tempfile import TemporaryDirectory
import time
from zipfile import ZipFile

import requests

# Also support invocation as a script alongside the historical benchmark scripts.
HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
sys.path.insert(0, str(HERE))
from benchmark import native_api_quality as qa  # noqa: E402
from native_api_judge_replay import local, proxy, write_json  # noqa: E402
from run_native_api_quality import READER, checksum, serve  # noqa: E402

ARCHIVE = HERE / "native_api_reader_data/results.zip"
SIGNAL = "LEVARA_INSUFFICIENT_EVIDENCE"
REFUSAL = "Недостаточно подтвержденного контекста для надежного ответа. Уточните запрос или добавьте больше данных."
SUITES = ("quality", "transfer", "property", "judge", "reader")


def rendered(status, reply):
    """Mirror the default RAG publication path, checked against archived native responses."""
    answer = ""
    if status == 200:
        answer = json.loads(reply)["choices"][0]["message"]["content"].strip()
    if answer == SIGNAL:
        return {"answer": REFUSAL, "abstained": True, "abstain_reason": "insufficient_evidence"}
    return {"answer": answer, "abstained": not answer, "abstain_reason": "" if answer else "generation_unavailable"}


def context(body):
    texts = {c["id"]: c["metadata"]["text"].strip() for c in body["chunks"]}
    return "\n".join(f"[{n}] {texts[key]}" for n, key in enumerate(body["evidence_ids"], 1))


def check_packet(request, body, question):
    data = json.loads(request)
    if len(data["messages"]) != 1 or data["messages"][0]["role"] != "user" or "response_format" in data:
        raise ValueError("expected the native free-text reader")
    msg = data["messages"][0]["content"]
    suffix = f"\n\nContext:\n{context(body)}\n\nQuestion: {question}\n\nAnswer:"
    if not msg.endswith(suffix):
        raise ValueError("model context does not match the native selected sources")
    return msg[:-len(suffix)]


def save_packets(output, suite, raw, calls, dataset, origin):
    visible = json.loads((dataset / "visible.json").read_bytes())
    if raw["visible_sha256"] != checksum(dataset / "visible.json"):
        raise ValueError("fixture hash differs from the collected packets")
    items = {}
    questions = visible["questions"]
    if [q["id"] for q in questions] != [r["id"] for r in raw["rows"]] or set(calls) != {q["id"] for q in questions}:
        raise ValueError("lost or reordered input")
    for question, row in zip(questions, raw["rows"], strict=True):
        key = row["id"]
        body = row["http"]["body"]
        if len(calls[key]) != 1 or not body["evidence_ids"]:
            raise ValueError(f"expected one complete reader request for {key}")
        call = calls[key][0]
        check_packet(call["request"], body, question["text"])
        for field, value in rendered(call["http_status"], call["response"]).items():
            if body.pop(field) != value:
                raise ValueError(f"native response mismatch for {key}/{field}")
        items[key] = call["request"]
    write_json(output / f"{suite}.json", {"origin": origin, "requests": items, "raw": raw})


def archive(args):
    with ZipFile(args.archive) as z:
        for suite in SUITES:
            def read(name):
                return json.loads(z.read(f"{suite}/{name}.json"))
            save_packets(args.output, suite, read("default"), read("default-calls"),
                         HERE / f"native_api_{suite}_data", f"archive:{checksum(args.archive)}")


class Capture:
    """Always return a fixed dummy completion. Only the production request is retained."""
    def __init__(self):
        self.errors = []
        self.calls = []

    def dispatch(self, raw, forward):
        reply = json.dumps({"choices": [{"message": {"role": "assistant", "content": SIGNAL}}]}).encode()
        self.calls.append({"request": raw.decode(), "response": reply.decode(), "http_status": 200})
        return 200, reply


def capture(args):
    embed = local(args.embed)
    visible = args.dataset / "visible.json"
    corpus = json.loads(visible.read_bytes())
    recorder = Capture()
    with TemporaryDirectory(prefix="levara-packets-") as work, requests.Session() as session:
        session.trust_env = False
        response = session.post(embed, json={"model": args.embed_model, "input": ["packet preflight"]}, timeout=120)
        response.raise_for_status()
        if len(response.json()["data"][0]["embedding"]) != 768:
            raise ValueError("benchmark requires 768-dimensional embeddings")
        with proxy(recorder, session, "", "") as llm:
            env = {"LLM_PROVIDER": "openai", "LLM_MODEL": READER, "LLM_ENDPOINT": llm,
                   "LEVARA_RAG_ANSWER_CONTRACT": "0", "LEVARA_RAG_ABSTAIN_THRESHOLD": "0"}
            with serve(args.candidate.resolve(), Path(work), args.port, secrets.token_urlsafe(48), "capture",
                       embed, snapshots=True, embed_model=args.embed_model, service_env=env) as url:
                users = qa.seed(url, corpus)
                rows, calls = [], {}
                for q in corpus["questions"]:
                    start = len(recorder.calls)
                    result = qa.run(url, {"questions": [q]}, users)
                    rows.extend(result["rows"])
                    calls[q["id"]] = recorder.calls[start:]
    if recorder.errors:
        raise RuntimeError(recorder.errors)
    raw = {**result, "rows": rows, "visible_sha256": checksum(visible), "runner_sha256": checksum(Path(qa.__file__))}
    save_packets(args.output, args.dataset.name, raw, calls, args.dataset,
                 {"binary_sha256": checksum(args.candidate), "embed_model": args.embed_model, "kind": "native"})


def oracle(args):
    """Replace the selected evidence only, using the separately frozen oracle source list."""
    dataset = args.dataset
    suite = dataset.name
    data = json.loads((args.packets / f"{suite}.json").read_bytes())
    visible = json.loads((dataset / "visible.json").read_bytes())
    gold = json.loads((dataset / "gold.json").read_bytes())
    if data["raw"]["visible_sha256"] != checksum(dataset / "visible.json"):
        raise ValueError("source corpus changed")
    sources = {(s["owner"], s["key"]): qa.dated(s) for s in visible["sources"]}
    for q, row in zip(visible["questions"], data["raw"]["rows"], strict=True):
        key = q["id"]
        if row["id"] != key:
            raise ValueError("oracle question order changed")
        body = row["http"]["body"]
        req = json.loads(data["requests"][key])
        instruction = check_packet(data["requests"][key], body, q["text"])
        keys = gold[key]["oracle_sources"]
        if not 0 < len(keys) <= 5 or len(set(keys)) != len(keys) or not set(gold[key]["sources"]) <= set(keys):
            raise ValueError(f"invalid oracle packet for {key}")
        body["chunks"] = [{"id": "oracle:" + k, "metadata": {"text": sources[q["owner"], k]}} for k in keys]
        body["evidence_ids"] = [c["id"] for c in body["chunks"]]
        req["messages"][0]["content"] = f"{instruction}\n\nContext:\n{context(body)}\n\nQuestion: {q['text']}\n\nAnswer:"
        data["requests"][key] = json.dumps(req, ensure_ascii=False, separators=(",", ":"))
        # Scores use the real MCP owner check. Retrieval confidence/verification from the original
        # HTTP query does not describe this synthetic context.
        row["http"]["body"] = {k: body[k] for k in ("chunks", "evidence_ids")}
    data["origin"] = {"kind": "oracle", "source_packets_sha256": checksum(args.packets / f"{suite}.json"),
                      "gold_sha256": checksum(dataset / "gold.json")}
    write_json(args.output / f"{suite}.json", data)


def model_request(raw, model):
    old = json.loads(raw)
    pattern = r'("model"\s*:\s*)' + re.escape(json.dumps(READER))
    changed, count = re.subn(pattern, lambda m: m[1] + json.dumps(model), raw)
    if old["model"] != READER or count != 1 or json.loads(changed) != {**old, "model": model}:
        raise ValueError("could not replace only the model tag")
    return changed


def run(args):
    endpoint = local(args.ollama)
    with requests.Session() as session:
        session.trust_env = False
        tags = session.get(endpoint + "/api/tags", timeout=12, allow_redirects=False)
        tags.raise_for_status()
        digest = next((m["digest"] for m in tags.json()["models"] if m["name"] == args.model), None)
        if not digest:
            raise ValueError("requested local model is not installed")
    packs = sorted(args.packets.glob("*.json"))
    if not packs:
        raise ValueError("no frozen packet files")
    write_json(args.output / "runtime.json", {"model": args.model, "model_digest": digest, "workers": args.workers,
               "runner_sha256": checksum(Path(__file__)), "packets": {p.name: checksum(p) for p in packs},
               "timing": "one direct local model request, excludes retrieval and HTTP renderer"})
    for pack in packs:
        data = json.loads(pack.read_bytes())
        dest = args.output / pack.stem
        dest.mkdir()
        def infer(row):
            req = model_request(data["requests"][row["id"]], args.model)
            start = time.monotonic()
            # Each call owns a Session so parallel clients never share mutable state.
            with requests.Session() as session:
                session.trust_env = False
                try:
                    resp = session.post(endpoint + "/v1/chat/completions", data=req.encode(), timeout=180,
                                        headers={"Content-Type": "application/json"}, allow_redirects=False)
                    status, reply = resp.status_code, resp.text
                except requests.RequestException as exc:
                    status, reply = 0, str(exc)
            ms = (time.monotonic() - start) * 1000
            call = {"request": req, "response": reply, "http_status": status, "model_ms": ms}
            body = row["http"]["body"]
            try:
                body.update(rendered(status, reply))
            except (ValueError, KeyError, AttributeError, IndexError, TypeError) as exc:
                call["parse_error"] = str(exc)
                body.update(rendered(0, ""))
            row["http"]["ms"] = ms
            return row["id"], [call]
        with ThreadPoolExecutor(max_workers=args.workers) as pool:
            calls = dict(pool.map(infer, data["raw"]["rows"]))
        write_json(dest / "calls.json", calls)
        write_json(dest / "raw.json", {**data["raw"], "runner_sha256": checksum(Path(__file__)),
                                       "packet_sha256": checksum(pack)})
        print(f"{pack.stem}: {len(calls)} requests", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="mode", required=True)
    for mode in ("archive", "capture", "oracle", "run"):
        p = subs.add_parser(mode)
        p.add_argument("--output", type=Path, required=True)
        if mode in ("capture", "oracle"):
            p.add_argument("--dataset", type=Path, required=True)
        if mode in ("oracle", "run"):
            p.add_argument("--packets", type=Path, required=True)
        if mode == "archive":
            p.add_argument("--archive", type=Path, default=ARCHIVE)
        elif mode == "capture":
            p.add_argument("--candidate", type=Path, required=True)
            p.add_argument("--embed", default="http://127.0.0.1:9101/v1/embeddings")
            p.add_argument("--embed-model", default="embeddinggemma-300m")
            p.add_argument("--port", type=int, default=18632)
        elif mode == "run":
            p.add_argument("--model", required=True)
            p.add_argument("--ollama", default="http://127.0.0.1:18629")
            p.add_argument("--workers", type=int, default=1)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=False)
    {"archive": archive, "capture": capture, "oracle": oracle, "run": run}[args.mode](args)


if __name__ == "__main__":
    main()
