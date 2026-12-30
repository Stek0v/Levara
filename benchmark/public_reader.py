"""Paired local Ollama reader over public annotated context and frozen SQL retrieval.

Run as python3 -m benchmark.public_reader. The manifest, inputs and per-call
outputs allow a stopped run to resume without changing the cohort or prompting.
"""
import argparse
import hashlib
import json
from pathlib import Path
from urllib.parse import urlsplit

import requests

from .factual_answer_quality import EVIDENCE_PROMPT, digest
from .public_reader_context import prepare

ARMS = ("oracle", "retrieved")
OPTIONS = {"temperature": 0, "seed": 41, "num_ctx": 32768, "num_predict": 384}


def serialized(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def fingerprint(value):
    return hashlib.sha256(serialized(value).encode()).hexdigest()


def loopback(url):
    u = urlsplit(url)
    if u.scheme != "http" or u.hostname not in {"127.0.0.1", "localhost", "::1"} or u.username or u.password or u.path not in {"", "/"} or u.query or u.fragment:
        raise ValueError("expected an explicit loopback Ollama origin")
    return url.rstrip("/")


def model_info(session, url, model):
    response = session.get(url + "/api/tags", timeout=5, allow_redirects=False)
    response.raise_for_status()
    return next(m for m in response.json()["models"] if m["name"] == model)["digest"]


def schema(keys):
    # The oracle can contain more than five independent turns. An enum of single
    # keys is linear in packet size; enforce distinct choices again on receipt.
    branches = []
    for status, minimum in (("answer", 1), ("conflict", 2), ("unknown", 0)):
        if len(keys) < minimum:
            continue
        fields = {"status": {"const": status},
                  "answer": {"type": "string" if status == "answer" else "null"},
                  "source_keys": ({"type": "array", "items": {"enum": keys}, "minItems": minimum,
                                   "maxItems": len(keys), "uniqueItems": True} if minimum else {"const": []}),
                  "quotes": {"const": {}}}
        branches.append({"type": "object", "properties": fields, "required": list(fields), "additionalProperties": False})
    return {"oneOf": branches}


def packet(case, arm):
    visible = [{"key": s["key"], "value": s["value"]} for s in case[arm]]
    body = {"records": visible, "question": case["question"]}
    if case["question_date"]:
        body["question_date"] = case["question_date"]
    return body


def selection_valid(reply, keys):
    if not isinstance(reply, dict) or set(reply) != {"status", "answer", "source_keys", "quotes"} or reply["quotes"] != {}:
        return False
    selected = reply["source_keys"]
    if not isinstance(selected, list) or not all(isinstance(k, str) and k in keys for k in selected) or len(selected) != len(set(selected)):
        return False
    if reply["status"] == "answer":
        return bool(selected) and isinstance(reply["answer"], str) and bool(reply["answer"].strip())
    return reply["answer"] is None and ((reply["status"] == "unknown" and not selected)
                                        or (reply["status"] == "conflict" and len(selected) >= 2))


def generate(session, url, model, body):
    keys = [s["key"] for s in body["records"]]
    messages = [{"role": "system", "content": EVIDENCE_PROMPT},
                {"role": "user", "content": json.dumps(body, ensure_ascii=False)}]
    res = session.post(url + "/api/chat", json={"model": model, "messages": messages, "stream": False, "think": False,
                       "format": schema(keys), "options": OPTIONS}, timeout=240, allow_redirects=False)
    res.raise_for_status()
    raw = res.json()
    if not raw["done"] or raw["prompt_eval_count"] >= OPTIONS["num_ctx"] - OPTIONS["num_predict"]:
        raise RuntimeError("incomplete generation or potential context overflow")
    content = raw["message"]["content"]
    try:
        parsed = json.loads(content)
    except json.JSONDecodeError:
        parsed = None
    valid = raw.get("done_reason") == "stop" and selection_valid(parsed, keys)
    return {"reply": parsed, "raw": content, "valid": valid, "stop": raw["done_reason"],
            "tokens_in": raw["prompt_eval_count"], "tokens_out": raw["eval_count"]}


def run(args):
    url = loopback(args.url)
    cases = sorted(prepare(args.cache, args.fixture, args.report, args.per_group, args.seed),
                   key=lambda c: fingerprint([args.seed, c["dataset"], c["qid"]]))
    with requests.Session() as session:
        session.trust_env = False
        manifest = {"model": args.model, "model_digest": model_info(session, url, args.model),
                    "options": OPTIONS, "prompt_sha256": fingerprint(EVIDENCE_PROMPT), "cases_sha256": fingerprint(cases),
                    "code_sha256": digest(__file__), "capture_sha256": digest(args.report),
                    "per_group": args.per_group, "seed": args.seed, "questions": len(cases)}
        args.output.mkdir(parents=True, exist_ok=True)
        source = args.output / "cases.json"
        metadata = args.output / "manifest.json"
        if metadata.exists():
            if json.loads(metadata.read_text()) != manifest or fingerprint(json.loads(source.read_text())) != manifest["cases_sha256"]:
                raise ValueError("existing run differs from current inputs, code, model or parameters")
        else:
            if any(args.output.iterdir()):
                raise ValueError("new run requires an empty output directory")
            source.write_text(serialized(cases))
            metadata.write_text(json.dumps(manifest, indent=2))
        for i, case in enumerate(cases):
            for arm in (ARMS if i % 2 == 0 else reversed(ARMS)):
                ident = {"dataset": case["dataset"], "qid": case["qid"], "arm": arm}
                path = args.output / f"{i:04}-{arm}.json"
                body = packet(case, arm)
                context_hash = fingerprint(body)
                if path.exists():
                    old = json.loads(path.read_text())
                    if old["identity"] != ident or old["context_sha256"] != context_hash:
                        raise ValueError(f"mismatched existing reply {path}")
                    continue
                row = {"identity": ident, "context_sha256": context_hash, **generate(session, url, args.model, body)}
                temp = path.with_suffix(".tmp")
                temp.write_text(serialized(row))
                temp.replace(path)
            print(f"{i+1}/{len(cases)} {case['dataset']} {case['group']}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("cache", "fixture", "report", "output"):
        parser.add_argument("--"+name, type=Path, required=True)
    parser.add_argument("--url", required=True)
    parser.add_argument("--model", default="qwen2.5:1.5b")
    parser.add_argument("--per-group", type=int, default=16, help="Zero selects the full six strata")
    parser.add_argument("--seed", default="public-reader-v1")
    run(parser.parse_args())
