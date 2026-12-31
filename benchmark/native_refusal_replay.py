"""Re-read archived dev refusals with the Go reader, then audit the paired output offline."""
import argparse
from collections import Counter
from copy import deepcopy
import json
from math import ceil
import os
from pathlib import Path
import subprocess
import time
from zipfile import ZipFile

from native_api_reader_compare import HERE, SIGNAL, check_packet, local, proxy, qa, rendered, requests, write_json
from benchmark import native_api_grounding as audit

ARCHIVE = HERE / "native_api_capacity_results.zip"
DEV = HERE / "native_api_balanced_data/dev"


def original():
    with ZipFile(ARCHIVE) as z:
        raw, calls, runtime = [json.loads(z.read("l-real/" + name + ".json"))
                               for name in ("dev/raw", "dev/calls", "runtime")]
    if qa.digest(DEV / "visible.json") != raw["visible_sha256"]:
        raise ValueError("dev corpus differs from original")
    visible = audit.load(DEV / "visible.json")
    inputs = []
    for q, row in zip(visible["questions"], raw["rows"], strict=True):
        key = q["id"]
        if row["id"] != key:
            raise ValueError("unpaired original")
        call, = calls[key]
        body = row["http"]["body"]
        check_packet(call["request"], body, q["text"])
        if any(body[k] != v for k, v in rendered(call["http_status"], call["response"]).items()):
            raise ValueError("archived decision mismatch")
        reply = json.loads(call["response"])["choices"][0]["message"]["content"].strip()
        if reply != SIGNAL:
            continue
        allowed = {qa.dated(s) for s in visible["sources"] if s["owner"] == q["owner"]}
        mapping = {c["id"]: c["metadata"]["text"] for c in body["chunks"]}
        ids = body["evidence_ids"]
        if not ids or len(set(ids)) != len(ids) or not set(mapping.values()) <= allowed:
            raise ValueError("invalid or out-of-scope packet")
        inputs.append(dict(id=key, question=q["text"], ids=ids, texts=[mapping[i] for i in ids]))
    return visible, raw, runtime, inputs


class Recorder:
    def __init__(self):
        self.calls = []
        self.errors = []

    def dispatch(self, raw, forward):
        start = time.monotonic()
        status, reply = forward(raw, False)
        self.calls.append(dict(request=raw.decode(), response=reply.decode(), http_status=status,
                               ms=(time.monotonic() - start) * 1000))
        return status, reply


def replay(args):
    _, _, runtime, inputs = original()
    endpoint = local(args.ollama)
    models = qa.api(endpoint, "/api/tags")["models"]
    if not any(m["name"] == runtime["model"] and m["digest"] == runtime["model_digest"] for m in models):
        raise ValueError("expected archived local model")
    out = args.output.resolve()
    out.mkdir(parents=True, exist_ok=False)
    (out / "input.jsonl").write_text("".join(json.dumps(item) + "\n" for item in inputs))
    write_json(out / "run.json", dict(model=runtime["model"], digest=runtime["model_digest"],
               binary=qa.digest(args.binary), archive=qa.digest(ARCHIVE), runner=qa.digest(Path(__file__))))
    for n in range(1, 4):
        recorder = Recorder()
        with requests.Session() as session, proxy(recorder, session, endpoint, endpoint) as url:
            session.trust_env = False
            env = dict(os.environ, REPLAY_MODEL=runtime["model"], REPLAY_ENDPOINT=url,
                       REPLAY_INPUT=str(out / "input.jsonl"), REPLAY_OUTPUT=str(out / f"{n}.jsonl"))
            subprocess.run([args.binary.resolve(), "-test.run", "^TestRAGRetryReplay$",
                            "-test.timeout", "60m"], env=env, check=True)
        write_json(out / f"{n}-calls.json", recorder.calls)
        if recorder.errors or len(recorder.calls) != len(inputs):
            raise ValueError(f"missing calls: {recorder.errors}")
        print(f"repeat {n}: {len(recorder.calls)} retries", flush=True)


def score(out):
    visible, baseline, runtime, inputs = original()
    gold = audit.load(DEV / "gold.json")
    arms = {"base": baseline}
    costs = {}
    first_requests = None
    for n in range(1, 4):
        rows = [json.loads(line) for line in (out / f"{n}.jsonl").read_text().splitlines()]
        calls = audit.load(out / f"{n}-calls.json")
        requests_raw = [c["request"] for c in calls]
        if first_requests is not None and first_requests != requests_raw:
            raise ValueError("repeat changed requests")
        first_requests = requests_raw
        arm = deepcopy(baseline)
        by_id = {r["id"]: r["http"] for r in arm["rows"]}
        tokens = Counter()
        for item, row, call in zip(inputs, rows, calls, strict=True):
            req = json.loads(call["request"])
            if (row["id"] != item["id"] or req["model"] != runtime["model"] or req["max_tokens"] > 512
                    or item["question"] not in req["messages"][-1]["content"]):
                raise ValueError("unpaired request or unexpected budget")
            if call["http_status"] != 200:
                raise ValueError("model transport failed")
            usage = json.loads(call["response"])["usage"]
            for field in ("prompt_tokens", "completion_tokens"):
                tokens[field] += usage[field]
            target = by_id[item["id"]]
            target["body"].update(row["overrides"] or {})
            target["ms"] += call["ms"]
        costs[str(n)] = dict(calls=len(calls), tokens=tokens, statuses=Counter(r["retry_status"] for r in rows),
                             p95_retry_ms=sorted(c["ms"] for c in calls)[ceil(.95 * len(calls))-1])
        arms[str(n)] = arm
    index, blind = audit.prepare(visible, gold, arms)
    with ZipFile(ARCHIVE) as z:
        prior = json.loads(z.read("blindwork/out-d3.json"))
    pending = {k: v for k, v in blind.items() if k not in prior}
    audit.write(out / "blind.json", pending)
    audit.write(out / "index.json", index)
    audit.write(out / "cost.json", costs)
    audit.write(out / "strict.json", {k: qa.score(v, visible, gold) for k, v in arms.items()})
    print(len(pending), "new reviews required")
    if (out / "reviews.json").exists():
        reviews = audit.load(out / "reviews.json")
        if set(reviews) != set(pending):
            raise ValueError("review coverage mismatch")
        reviews.update({k: prior[k] for k in blind if k in prior})
        audit.write(out / "grounded.json", audit.adjudicate(index, reviews))


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--binary", type=Path, help="Compiled internal/http test executable. Omit for offline scoring.")
    p.add_argument("--ollama", default="http://127.0.0.1:18629")
    args = p.parse_args()
    if args.binary:
        replay(args)
    score(args.output)
