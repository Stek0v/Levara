"""Exercise two isolated users through live MCP and REST. Open gold only in the score command."""
import argparse
from collections import Counter
from hashlib import sha256
from http.client import HTTPConnection
import json
from math import ceil
import os
from pathlib import Path
import re
import secrets
import time
from urllib.parse import urlsplit

from .factual_quality import rpc_result, tool_payload, validate_url

DATA = Path(__file__).with_name("native_api_quality_data")
ROOM = "archive"
COLLECTION = "native-dialogues"


def digest(path):
    return sha256(path.read_bytes()).hexdigest()


def dated(source):
    return f"{source['day']} {source['speaker']}: {source['text']}"


def api(url, path, body=None, token=None):
    origin = urlsplit(url)
    conn = HTTPConnection(origin.hostname, origin.port, timeout=180)
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    try:
        conn.request("GET" if body is None else "POST", path,
                     None if body is None else json.dumps(body).encode(), headers)
        resp = conn.getresponse()
        data = resp.read()
        if resp.status >= 300:
            raise RuntimeError(f"{path}: HTTP {resp.status} {data[:400]!r}")
        return json.loads(data)
    finally:
        conn.close()


def mcp(url, token, tool, args):
    payload = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
               "params": {"name": tool, "arguments": args}}
    return tool_payload(rpc_result(api(url, "/mcp", payload, token)))


def seed(url, visible):
    users = {}
    runs = {}
    for owner in sorted({s["owner"] for s in visible["sources"]}):
        reg = api(url, "/api/v1/auth/register", {"email": secrets.token_hex(12) + "@example.invalid",
                                                 "password": secrets.token_urlsafe(28)})
        token = reg["access_token"]
        identity = api(url, "/api/v1/auth/me", token=token)
        if identity.get("is_superuser") is not False or identity["id"] != reg["id"]:
            raise ValueError("expected an ordinary authenticated user")
        users[owner] = {"id": identity["id"], "token": token}
        sources = [s for s in visible["sources"] if s["owner"] == owner]
        for s in sources:
            result = mcp(url, token, "save_memory", {"key": s["key"], "value": dated(s), "collection": COLLECTION,
                                                     "room": ROOM, "hall": "fact"})
            if result.get("ok") is not True:
                raise ValueError("save_memory failed")
        job = api(url, "/api/v1/cognify", {"texts": [dated(s) for s in sources],
                                          "collection": "entities", "skip_graph": True}, token)
        job_id = job["pipeline_run_id"]
        deadline = time.monotonic() + 240
        while True:
            state = api(url, f"/api/v1/cognify/{job_id}/status", token=token)
            if state.get("status") == "COMPLETED":
                if state["chunks_created"] < len(sources):
                    raise ValueError(f"cognify produced too few chunks: {state}")
                runs[owner] = {"run_id": job_id, "chunks": state["chunks_created"]}
                break
            if state.get("status") != "RUNNING" or time.monotonic() >= deadline:
                raise RuntimeError(f"cognify did not complete: {state}")
            time.sleep(.25)
    return {"users": users, "ingest": runs}


def measured(call):
    start = time.monotonic()
    try:
        return {"body": call(), "ms": (time.monotonic() - start) * 1000}
    except (OSError, ValueError, KeyError, RuntimeError) as exc:
        return {"error": str(exc), "ms": (time.monotonic() - start) * 1000}


def run(url, visible, session):
    rows = []
    for question in visible["questions"]:
        token = session["users"][question["owner"]]["token"]
        text = question["text"]
        recall = measured(lambda: mcp(url, token, "recall_memory", {"query": text, "collection": COLLECTION,
                                                                     "room": ROOM, "hall": "fact"}))
        rag = measured(lambda: api(url, "/api/v1/search/text", {"query_text": text, "query_type": "RAG_COMPLETION",
                                "collection": "entities", "top_k": 5, "strict_grounded": True}, token))
        rows.append({"id": question["id"], "mcp": recall, "http": rag})
    return {"users": {key: u["id"] for key, u in session["users"].items()}, "ingest": session["ingest"], "rows": rows}


def score_case(row, question, label, sources, user_id):
    allowed = {s["key"]: dated(s) for s in sources if s["owner"] == question["owner"]}
    by_text = {text: key for key, text in allowed.items()}
    mcp_body = row["mcp"].get("body", {})
    recall = mcp_body.get("results") if isinstance(mcp_body, dict) else None
    mcp_valid = isinstance(recall, list) and all(isinstance(r, dict) for r in recall)
    recall = recall if mcp_valid else []
    http = row["http"].get("body")
    if not (isinstance(http, dict) and isinstance(http.get("answer"), str)
            and isinstance(http.get("chunks"), list) and all(isinstance(c, dict) and isinstance(c.get("id"), str)
            and isinstance(c.get("metadata"), dict) and isinstance(c["metadata"].get("text"), str) for c in http["chunks"])
            and isinstance(http.get("evidence_ids"), list) and all(isinstance(i, str) for i in http["evidence_ids"])):
        http = {}
    chunks = http.get("chunks", [])
    scoped = all(r.get("owner_id") == user_id and r.get("value") == allowed.get(r.get("key"))
                 and r.get("key") in allowed for r in recall)
    chunk_keys = {c["id"]: by_text.get(c.get("metadata", {}).get("text", "")) for c in chunks}
    scoped = scoped and all(chunk_keys.values())
    inventory = http.get("evidence_ids", [])
    inventory_ok = len(chunk_keys) == len(chunks) and len(set(inventory)) == len(inventory) and all(i in chunk_keys for i in inventory)
    # Hash only the reader input shared by both policies. The system instructions differ deliberately.
    model_packet_sha = None
    if http and inventory_ok:
        texts = {c["id"]: c["metadata"]["text"].strip() for c in chunks}
        packet = [question["text"], [[i, texts[i]] for i in inventory]]
        model_packet_sha = sha256(json.dumps(packet, ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()
    answer = http.get("answer", "")
    numbers = re.findall(r"\[(\d+)\]", answer)
    in_bounds = all(1 <= int(n) <= len(inventory) for n in numbers)
    from_text = {inventory[int(n)-1] for n in numbers if 1 <= int(n) <= len(inventory)}
    if "answer_status" in http:
        status = http["answer_status"]
        if status not in ("answer", "unknown", "conflict", "invalid", "unavailable"):
            status = "invalid"
        cited = http.get("cited_evidence_ids")
        valid = (isinstance(cited, list) and all(isinstance(i, str) for i in cited)
                 and len(set(cited)) == len(cited) and set(cited) == from_text)
    else:
        status = "unknown" if http.get("abstained") and http.get("abstain_reason") == "insufficient_evidence" else (
            "answer" if http.get("abstained") is False else "unavailable")
        cited, valid = sorted(from_text), True
    cited = cited if isinstance(cited, list) and all(isinstance(i, str) for i in cited) else []
    valid = valid and in_bounds and inventory_ok and all(i in inventory for i in cited)
    expect = set(label["sources"])
    chosen = {chunk_keys.get(i) for i in cited}
    executed = mcp_valid and bool(http)
    semantic = (status in ("answer", "unknown", "conflict") and bool(answer.strip()) and bool(inventory)
                and http.get("abstained") is (status == "unknown")
                and (status != "unknown" or http.get("abstain_reason") == "insufficient_evidence"))
    status_ok = semantic and status == label["status"]
    value_ok = bool(answer.strip()) and all(re.search(r"(?<!\w)" + re.escape(t) + r"(?!\w)", answer, re.I)
                                            for t in label["terms"])
    valid = bool(executed and semantic and valid and scoped and (
        (status == "unknown" and not cited) or
        (status == "answer" and cited) or (status == "conflict" and len(cited) >= 2)))
    exact = valid and chosen == expect
    return dict(id=row["id"], pair=label["pair"], expected=label["status"], status=status, status_ok=status_ok,
                value_and_status=bool(status_ok and value_ok), strict=bool(executed and scoped and status_ok and value_ok and exact),
                mcp_complete=expect <= {r.get("key") for r in recall} if expect else None,
                http_complete=expect <= {chunk_keys.get(i) for i in inventory} if expect else None,
                mcp_keys=[r.get("key") for r in recall], context_keys=[chunk_keys.get(i) for i in inventory],
                cited_keys=[chunk_keys.get(i) for i in cited], physical_ids=inventory, model_packet_sha256=model_packet_sha,
                exact_citations=exact, valid_citations=valid,
                matched_citations=len(expect & chosen), required_citations=len(expect), provided_citations=len(chosen),
                scope_ok=scoped, executed=executed, ms={arm: row[arm]["ms"] for arm in ("mcp", "http")})


def score(raw, visible, gold):
    questions = visible["questions"]
    ids = [q["id"] for q in questions]
    if ids != [r["id"] for r in raw["rows"]] or set(ids) != set(gold) or len(ids) != len(set(ids)):
        raise ValueError("cohort dropped, duplicated or reordered")
    rows = [score_case(r, q, gold[q["id"]], visible["sources"], raw["users"][q["owner"]])
            for q, r in zip(questions, raw["rows"], strict=True)]
    def count(name):
        return sum(r[name] is True for r in rows)

    pairs = {r["pair"] for r in rows}
    summary = {k: count(k) for k in ("executed", "strict", "status_ok", "value_and_status", "exact_citations",
                                      "mcp_complete", "http_complete")}
    summary.update(questions=len(rows), positive_sources=sum(bool(v["sources"]) for v in gold.values()),
                   pairs=len(pairs), pairs_strict=sum(all(r["strict"] for r in rows if r["pair"] == p) for p in pairs),
                   scope_errors=len(rows)-count("scope_ok"), invalid_citations=len(rows)-count("valid_citations"),
                   false_refusals=sum(r["expected"] == "answer" and r["status"] == "unknown" for r in rows),
                   answered_when_unknown=sum(r["expected"] == "unknown" and r["status"] == "answer" for r in rows),
                   by_status={s: dict(Counter(r["status"] for r in rows if r["expected"] == s)) for s in ("answer", "unknown", "conflict")},
                   citation_counts={k: sum(r[k] for r in rows) for k in ("matched_citations", "required_citations", "provided_citations")},
                   p95_ms={a: sorted(r["ms"][a] for r in rows)[ceil(.95*len(rows))-1] for a in ("mcp", "http")})
    return {"summary": summary, "rows": rows}


def paired_changes(a, b):
    if any(a[k] != b[k] for k in ("protocol_sha256", "visible_sha256", "gold_sha256", "scorer_sha256", "inference_sha256")):
        raise ValueError("different fixture, protocol, inference or scorer")
    before, after = a["rows"], b["rows"]
    if [x["id"] for x in before] != [x["id"] for x in after]:
        raise ValueError("unpaired question IDs")
    pairs = list(zip(before, after, strict=True))
    changes = {key: {"gained": [y["id"] for x, y in pairs if y[key] and not x[key]],
                     "lost": [y["id"] for x, y in pairs if x[key] and not y[key]]}
               for key in ("strict", "status_ok", "value_and_status", "exact_citations")}
    changes["changed_http_context"] = [y["id"] for x, y in pairs if x["context_keys"] != y["context_keys"]]
    changes["changed_mcp_context"] = [y["id"] for x, y in pairs if x["mcp_keys"] != y["mcp_keys"]]
    changes["different_or_unverified_model_packets"] = [y["id"] for x, y in pairs
        if not x["model_packet_sha256"] or x["model_packet_sha256"] != y["model_packet_sha256"]
        or x["physical_ids"] != y["physical_ids"]]
    return changes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="cmd", required=True)
    for name in ("seed", "run", "score"):
        p = subs.add_parser(name)
        p.add_argument("--visible", type=Path, default=DATA/"visible.json")
        if name != "score":
            p.add_argument("--url", required=True, type=validate_url)
            p.add_argument("--session", type=Path, required=name == "seed")
        else:
            p.add_argument("--raw", type=Path, required=True)
            p.add_argument("--gold", type=Path, default=DATA/"gold.json")
        if name != "seed":
            p.add_argument("--output", type=Path, required=True)
    paired = subs.add_parser("compare")
    for name in ("before", "after", "output"):
        paired.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()
    if args.cmd == "compare":
        a, b = [json.loads(p.read_bytes()) for p in (args.before, args.after)]
        changes = paired_changes(a, b)
        with args.output.open("x") as f:
            json.dump({"before": a["summary"], "after": b["summary"], "changes": changes}, f, indent=2)
            f.write("\n")
        return
    code_sha = digest(Path(__file__))
    visible = json.loads(args.visible.read_bytes())
    fingerprint = digest(args.visible)
    if args.cmd == "seed":
        with os.fdopen(os.open(args.session, os.O_EXCL|os.O_CREAT|os.O_WRONLY, 0o600), "w") as f:
            session = seed(args.url, visible)
            json.dump({**session, "visible_sha256": fingerprint}, f)
        return
    if args.cmd == "score":
        raw = json.loads(args.raw.read_bytes())
        if raw["visible_sha256"] != fingerprint:
            raise ValueError("visible fixture changed")
        result = score(raw, visible, json.loads(args.gold.read_bytes()))
        result.update(gold_sha256=digest(args.gold), raw_sha256=digest(args.raw), protocol_sha256=digest(DATA/"protocol.md"),
                      inference_sha256=raw["runner_sha256"], scorer_sha256=code_sha)
    else:
        if args.session:
            session = json.loads(args.session.read_bytes())
            if session["visible_sha256"] != fingerprint:
                raise ValueError("seed used a different corpus")
        else:
            session = seed(args.url, visible)
        result = run(args.url, visible, session)
    result.update(visible_sha256=fingerprint, runner_sha256=code_sha)
    with args.output.open("x") as f:
        json.dump(result, f, indent=2)
        f.write("\n")
    if "summary" in result:
        print(json.dumps(result["summary"], indent=2))


if __name__ == "__main__":
    main()
