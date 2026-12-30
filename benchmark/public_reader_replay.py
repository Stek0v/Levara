"""Run a new context selection against a frozen public-reader baseline and reused oracle."""
import argparse
import json
from pathlib import Path

import requests

from .factual_answer_quality import EVIDENCE_PROMPT, digest
from .public_reader import OPTIONS, fingerprint, generate, loopback, model_info, packet, serialized
from .public_reader_scores import load_run, summarize


def check_candidate(base, case, budget, previous):
    replaceable = {"retrieved", "retrieved_ids", "retrieved_refs"}
    if {k: v for k, v in base.items() if k not in replaceable} != {
            k: v for k, v in case.items() if k not in replaceable}:
        raise ValueError("candidate changed frozen question, annotations, or oracle")
    ids = case["retrieved_ids"]
    if ((case["dataset"], case["qid"]) != (budget["dataset"], budget["qid"])
            or budget["baseline_ids"] != base["retrieved_ids"] or budget["candidate_ids"] != ids
            or not len(ids) == len(set(ids)) == len(case["retrieved_refs"]) == len(case["retrieved"])
            or len(ids) > len(base["retrieved_ids"])
            or [s["key"] for s in case["retrieved"]] != [f"R{i+1}" for i in range(len(ids))]
            or budget["baseline_tokens"] != previous["tokens_in"]
            or not 0 < budget["candidate_tokens"] <= previous["tokens_in"]):
        raise ValueError(f"identity, sources or token budget mismatch for {case['qid']}")


def put(path, obj):
    temp = path.with_suffix(".tmp")
    temp.write_text(serialized(obj))
    temp.replace(path)


def replay(baseline, selection, output, url):
    base_manifest, pairs = load_run(baseline)
    cases = json.loads((selection / "cases.json").read_text())
    audit = json.loads((selection / "selection.json").read_text())
    if (audit["baseline_cases_sha256"] != base_manifest["cases_sha256"]
            or audit["cases_sha256"] != fingerprint(cases)
            or base_manifest["options"] != OPTIONS or base_manifest["prompt_sha256"] != fingerprint(EVIDENCE_PROMPT)
            or base_manifest["code_sha256"] != digest(Path(__file__).with_name("public_reader.py"))):
        raise ValueError("selector or frozen reader protocol changed")
    rows = list(zip(cases, pairs, audit["rows"], strict=True))
    for case, (base, prior), budget in rows:
        check_candidate(base, case, budget, prior["retrieved"])
    output.mkdir(exist_ok=True, parents=True)
    url = loopback(url)
    with requests.Session() as http:
        http.trust_env = False
        if model_info(http, url, base_manifest["model"]) != base_manifest["model_digest"]:
            raise ValueError("reader model changed")
        manifest = {**base_manifest, "cases_sha256": fingerprint(cases),
                    "baseline_cases_sha256": base_manifest["cases_sha256"], "selection_sha256": fingerprint(audit),
                    "replay_sha256": digest(__file__)}
        path = output / "manifest.json"
        if path.exists():
            if json.loads(path.read_text()) != manifest:
                raise ValueError("output contains a different replay")
        elif any(output.iterdir()):
            raise ValueError("output must be empty or contain this replay")
        else:
            put(path, manifest)
        put(output / "cases.json", cases)
        for i, (case, (_, prior), budget) in enumerate(rows):
            put(output / f"{i:04}-oracle.json", prior["oracle"])
            dest = output / f"{i:04}-retrieved.json"
            body = packet(case, "retrieved")
            identity = prior["retrieved"]["identity"]
            if dest.exists():
                reply = json.loads(dest.read_text())
            else:
                reply = {"identity": identity, "context_sha256": fingerprint(body),
                         **generate(http, url, base_manifest["model"], body)}
            if (reply["identity"] != identity or reply["context_sha256"] != fingerprint(body)
                    or reply["tokens_in"] != budget["candidate_tokens"]):
                raise ValueError(f"live context or actual token count differs for {case['qid']}")
            if not dest.exists():
                put(dest, reply)
            print(f"{i+1}/{len(rows)} {case['dataset']} {case['qid']}", flush=True)
    load_run(output)


def compare(before, after):
    if (before["judge"] != after["judge"] or before["scorer_sha256"] != after["scorer_sha256"]
            or before["nltk_version"] != after["nltk_version"]
            or before["manifest"]["cases_sha256"] != after["manifest"]["baseline_cases_sha256"]):
        raise ValueError("scoring protocol or parent baseline differs")
    pairs = []
    for old, new in zip(before["rows"], after["rows"], strict=True):
        if (old["dataset"], old["qid"], old["group"], old["oracle"]) != (
                new["dataset"], new["qid"], new["group"], new["oracle"]):
            raise ValueError("questions, order or oracle scores differ")
        pairs.append({"dataset": old["dataset"], "qid": old["qid"], "group": old["group"],
                      "oracle": old["retrieved"], "retrieved": new["retrieved"]})
    return {"direction": "SQL top-5 to budgeted neighbors", "summary": summarize(pairs)}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    cmd = parser.add_subparsers(dest="command", required=True)
    run = cmd.add_parser("run")
    for opt in ("baseline", "selection", "output"):
        run.add_argument("--"+opt, type=Path, required=True)
    run.add_argument("--url", required=True)
    score = cmd.add_parser("compare")
    for opt in ("before", "after"):
        score.add_argument("--"+opt, type=Path, required=True)
    args = parser.parse_args()
    if args.command == "run":
        replay(args.baseline, args.selection, args.output, args.url)
    else:
        print(json.dumps(compare(json.loads(args.before.read_text()), json.loads(args.after.read_text())), indent=2))
