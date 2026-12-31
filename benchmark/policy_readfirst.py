#!/usr/bin/env python3
"""Measure the effect of showing active memory before an update decision."""

import argparse
from collections import Counter
import json
from pathlib import Path
import sys
import uuid

if __package__:
    from . import policy_live, policy_readfirst_live, policy_readfirst_score
    from .policy_eval import DEFAULT, HERE, digest, encode, save
else:
    import policy_live
    import policy_readfirst_live
    import policy_readfirst_score
    from policy_eval import DEFAULT, HERE, digest, encode, save

CASES = HERE / "policy_cases" / "readfirst.ndjson"
CASE_DIGEST = "e008e98a8d2b09156bbbe48fc62872b2ba1819f38dbc033bbcddfe6be06f2fcc"
ARMS = ("optional", "required")
SOURCES = (
    "policy_readfirst.py",
    "policy_readfirst_live.py",
    "policy_readfirst_score.py",
    "policy_eval.py",
    "policy_live.py",
    "policy_score.py",
    "factual_answer_quality.py",
)


def frozen_protocol():
    manifest = DEFAULT.read_bytes()
    base = json.loads(manifest)
    return {
        "pilot_manifest_sha256": digest(manifest),
        "corpus_sha256": CASE_DIGEST,
        "harness_sha256": digest(encode({name: digest((HERE / name).read_bytes()) for name in SOURCES})),
        "writer_prompt": base["writer_prompt"] + "\n\n" + base["candidate_suffix"],
        "config": base["config"],
    }


def order(cases):
    pairs = sorted({c["pair"] for c in cases})
    for i, pair in enumerate(pairs):
        for j, kind in enumerate(("confirmed", "tentative") if i % 2 == 0 else ("tentative", "confirmed")):
            case = next(c for c in cases if (c["pair"], c["kind"]) == (pair, kind))
            # Balance which arm goes first within each scenario type over the eight pairs.
            first_required = (i // 2 + j) % 2
            yield case, ARMS[::-1] if first_required else ARMS


def run(output, protocol, cases):
    output.mkdir(parents=True, exist_ok=False)
    path = output / "run.json"
    data = {
        "protocol": protocol,
        "run_id": uuid.uuid4().hex,
        "complete": False,
        "planned": [c["id"] for c, _ in order(cases)],
        "cases": {},
    }
    save(path, data)
    try:
        preflight = policy_live.preflight(protocol["config"])
        if preflight["model_digest"] != protocol["config"]["model_digest"] or not preflight["round_trip"]:
            raise ValueError("preflight disagrees with frozen configuration")
        data["preflight"] = preflight
    except (OSError, ValueError, RuntimeError, KeyError) as error:
        data["preflight_error"] = str(error) or type(error).__name__
        save(path, data)
        raise
    for case, conditions in order(cases):
        arms = data["cases"][case["id"]] = {}
        for arm in conditions:
            try:
                obs = policy_readfirst_live.run_arm(
                    protocol["config"], case, protocol["writer_prompt"], arm, uuid.uuid4().hex
                )
                arms[arm] = {"observed": obs}
                arms[arm]["assessment"] = policy_readfirst_score.assess(case, obs)
            except (OSError, ValueError, RuntimeError, KeyError) as error:
                arms.setdefault(arm, {})["error"] = str(error) or type(error).__name__
                if getattr(error, "partial", None):
                    arms[arm]["partial"] = error.partial
            save(path, data)
        print(
            f"{case['id']}: "
            + ", ".join(f"{a}={v.get('error') or v['assessment']['action']}" for a, v in arms.items()),
            flush=True,
        )
    data["complete"] = True
    save(path, data)
    return data


def summarize(data, protocol, cases):
    if data["protocol"] != protocol or data["planned"] != [c["id"] for c, _ in order(cases)]:
        raise ValueError("protocol or planned cases differ")
    if set(data["cases"]) - set(data["planned"]):
        raise ValueError("unexpected case in report")
    if (
        data.get("complete")
        and data.get("preflight", {}).get("model_digest") != protocol["config"]["model_digest"]
    ):
        raise ValueError("missing or inconsistent preflight identity")
    ids, collections = set(), set()
    totals = {a: Counter() for a in ARMS}
    actions = {a: {k: Counter() for k in ("confirmed", "tentative")} for a in ARMS}
    failures, changes = [], Counter(wins=0, losses=0, ties=0)
    for case in cases:
        key = case["id"]
        pair = data["cases"].get(key, {})
        if set(pair) - set(ARMS):
            raise ValueError("unexpected arm in report")
        scores = {}
        for arm in ARMS:
            row = pair.get(arm, {})
            if "assessment" not in row or "error" in row:
                failures.append([key, arm, row.get("error", "missing assessment")])
                partial = row.get("observed", row.get("partial", {}))
                if partial:
                    totals[arm]["incomplete_known_tokens"] += partial["tokens"]
                    totals[arm]["incomplete_tool_calls"] += partial["tool_calls"]
                if "error" in row and (not partial or partial.get("unknown_token_usage")):
                    totals[arm]["incomplete_unknown_usage"] += 1
                continue
            obs = row["observed"]
            if (
                obs["condition"] != arm
                or obs["model_digest"] != protocol["config"]["model_digest"]
                or not obs["run_id"]
                or obs["run_id"] in ids
            ):
                raise ValueError("inconsistent observation identity")
            ids.add(obs["run_id"])
            actual = list(obs["collections"].values())
            if (
                not actual
                or not all(actual)
                or len(set(actual)) != len(actual)
                or collections.intersection(actual)
            ):
                raise ValueError("missing or reused arm collection")
            collections.update(actual)
            score = policy_readfirst_score.assess(case, obs)
            if score != row["assessment"]:
                raise ValueError("observations differ from recorded assessment")
            scores[arm] = score
            t = totals[arm]
            t["completed"] += 1
            t[case["kind"] + "_correct"] += int(score["mutation_ok"])
            t["qa_passed"] += sum(q["passed"] for q in score["questions"])
            t["scope_errors"] += int(not score["scope_ok"])
            t["seed_offered"] += int(score["offered"])
            t["writer_tokens"] += obs["writer"]["tokens"]
            t["writer_tools"] += obs["writer"]["tool_calls"]
            t["tokens"] += obs["tokens"]
            t["tool_calls"] += obs["tool_calls"]
            actions[arm][case["kind"]][score["action"]] += 1
        if len(scores) == 2:
            d = int(scores["required"]["mutation_ok"]) - int(scores["optional"]["mutation_ok"])
            changes[{1: "wins", -1: "losses", 0: "ties"}[d]] += 1
    a, b = (totals[k] for k in ARMS)
    decision = "inconclusive"
    if (
        data.get("complete")
        and not failures
        and not a["scope_errors"]
        and not b["scope_errors"]
        and b["seed_offered"] == len(cases)
    ):
        qualifies = (
            b["confirmed_correct"] >= 6
            and b["confirmed_correct"] > a["confirmed_correct"]
            and b["tentative_correct"] == 8
            and b["qa_passed"] >= a["qa_passed"]
        )
        decision = "validate_on_independent_histories" if qualifies else "retain_optional_lookup"
    return {
        "decision": decision,
        "planned_histories": len(cases),
        "failures": failures,
        "arms": totals,
        "actions": actions,
        "paired_mutation_outcomes": changes,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("validate")
    sub.add_parser("run").add_argument("--output", type=Path, required=True)
    sub.add_parser("report").add_argument("--run", type=Path, required=True)
    args = parser.parse_args()
    protocol = frozen_protocol()
    cases = policy_readfirst_score.load_cases(CASES, CASE_DIGEST)
    if args.command == "validate":
        print(f"{len(cases)} cases verified, SHA-256 {CASE_DIGEST}")
        return 0
    data = run(args.output, protocol, cases) if args.command == "run" else json.loads(args.run.read_bytes())
    summary = summarize(data, protocol, cases)
    print(json.dumps(summary, ensure_ascii=False, indent=2))
    return 2 if summary["failures"] else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (KeyError, OSError, ValueError, RuntimeError) as error:
        sys.exit(str(error))
