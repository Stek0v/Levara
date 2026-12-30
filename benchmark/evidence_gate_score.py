"""Recompute paired selection metrics without an LLM. Argument: extracted results directory."""
from collections import Counter, defaultdict
import json
from math import ceil
from pathlib import Path
import sys
from zipfile import ZipFile

import evidence_gate as gate


def read_rows(file):
    rows = [json.loads(line) for line in file.read_text().splitlines()]
    if len({row["id"] for row in rows}) != len(rows):
        raise ValueError("duplicate decision")
    return {row["id"]: row for row in rows}


def verify_candidate(p, row):
    calls = row["calls"]
    if len(calls) != (2 if calls[0]["passed"] else 1):
        raise ValueError("missing or unexpected packet check")
    for index, call in enumerate(calls):
        stage = ("excerpts", "packet")[index]
        prompt, payload, _ = gate.spec(p, stage)
        system, user = call["request"]["messages"]
        if (call["stage"] != stage or system["content"] != prompt or json.loads(user["content"]) != payload):
            raise ValueError("different verification request")
        passed = False
        if "error" not in call:
            choice = json.loads(call["response"])["choices"][0]
            verdict = json.loads(choice["message"]["content"], object_pairs_hook=gate.audit.unique_keys)
            passed = choice["finish_reason"] == "stop" and gate.passes(p, stage, verdict)
        if passed != call["passed"]:
            raise ValueError("changed verification decision")
    if row["accepted"] != calls[-1]["passed"]:
        raise ValueError("inconsistent gate")


def verified(directory):
    split = directory.name
    runtime, packets, ids = gate.inputs(split)
    meta = gate.audit.load(directory / "manifest.json")
    if (meta["runner_sha256"] != gate.qa.digest(Path(gate.__file__)) or
            meta["ids"] != ids or meta["model_digest"] != runtime["model_digest"] or
            meta["input_sha256"] != gate.qa.digest(gate.RETRIES if split == "dev" else gate.FRESH)):
        raise ValueError("changed model, packets or benchmark")
    control = read_rows(directory / "control.jsonl")
    control_calls = gate.audit.load(directory / "control-calls.json")
    candidate = read_rows(directory / "gate.jsonl")
    if not packets.keys() == control.keys() == control_calls.keys() == candidate.keys():
        raise ValueError("incomplete decisions")
    for digest, p in packets.items():
        row = candidate[digest]
        verify_candidate(p, row)
        row["packet"] = p
        control[digest]["calls"] = [control_calls[digest]]
    return ids, {"property": control, "split_review": candidate}


def cost(rows):
    total = Counter()
    delays = []
    for row in rows:
        delays.append(sum(c["ms"] for c in row["calls"]))
        for call in row["calls"]:
            total["calls"] += 1
            total["errors"] += "error" in call or call.get("http_status") != 200
            if call.get("http_status") == 200:
                usage = json.loads(call["response"])["usage"]
                for field in ("prompt_tokens", "completion_tokens"):
                    total[field] += usage[field]
    return dict(total, p95_review_ms=round(sorted(delays)[ceil(.95*len(delays))-1]))


def confusion(accepted, valid):
    return ("tp" if valid else "fp") if accepted else ("fn" if valid else "tn")


def stage_counts(row, counts, valid):
    """Count each gate condition on the applicable proposal universe, including rejected drafts."""
    label = "valid" if valid else "invalid"
    for call in row["calls"]:
        if "stage" not in call:
            continue
        counts[label][call["stage"] + "_tested"] += 1
        counts[label][call["stage"] + "_passed"] += bool(call["passed"])
        if "error" in call:
            counts[label]["error"] += 1
            continue
        verdict = json.loads(json.loads(call["response"])["choices"][0]["message"]["content"])
        if call["stage"] == "excerpts":
            for field in gate.CHECKS:
                counts[label][field] += isinstance(verdict, dict) and verdict.get(field) is True
        elif not call["passed"]:
            if isinstance(verdict, dict) and verdict.get("status") == row["packet"]["status"]:
                counts[label]["incomplete_or_uncited_sources"] += 1
            else:
                counts[label]["status_mismatch"] += 1


def dev(directory):
    ids, arms = verified(directory)
    with ZipFile(gate.RETRIES) as z:
        judgments = json.loads(z.read("run/grounded.json"))
        strict = json.loads(z.read("run/strict.json"))["base"]["rows"]
    results = {}
    for rep in ("1", "2", "3"):
        results[rep] = {}
        for arm in ("baseline", "retry", "ideal", *arms):
            counts = Counter()
            by_kind = defaultdict(Counter)
            selections, decisions = {}, []
            stages = defaultdict(Counter)
            for base, retry, info in zip(judgments["base"]["rows"], judgments[rep]["rows"], strict, strict=True):
                key = base["id"]
                if key != retry["id"] or key != info["id"]:
                    raise ValueError("unpaired results")
                expected = base["expected"]
                kind = ("direct" if info["required_citations"] == 1 else "chain") if expected == "answer" else expected
                digest = ids.get(rep+"/"+key)
                chosen = base
                if digest:
                    valid = retry["grounded_with_status"]
                    accepted = arm == "retry" or arm == "ideal" and valid
                    if arm in arms:
                        row = arms[arm][digest]
                        decisions.append(row)
                        stage_counts(row, stages, valid)
                        accepted = row["accepted"]
                    verdict = confusion(accepted, valid)
                    selections[key] = verdict
                    counts[verdict] += 1
                    by_kind[kind][verdict] += 1
                    if accepted:
                        chosen = retry
                elif base != retry:
                    raise ValueError("unrecorded change")
                counts["false_refusals"] += expected == "answer" and chosen["status"] == "unknown"
                counts["published_missing"] += expected == "unknown" and chosen["status"] in {"answer","conflict"}
                for field in ("grounded", "grounded_with_status", "strict"):
                    counts[field] += chosen[field]
                    by_kind[kind][field] += chosen[field]
            results[rep][arm] = dict(total=counts, by_kind=by_kind, proposals=selections, stages=stages,
                                     cost=cost(decisions) if decisions else None)
    return results


def fresh(directory):
    ids, arms = verified(directory)
    results = {}
    for arm, decisions in arms.items():
        counts, pairs = Counter(), defaultdict(list)
        by_kind = defaultdict(Counter)
        selections = {}
        stages = defaultdict(Counter)
        for row in gate.audit.load(gate.FRESH):
            decision = decisions[ids[row["id"]]]
            stage_counts(decision, stages, row["valid"])
            verdict = confusion(decision["accepted"], row["valid"])
            counts[verdict] += 1
            by_kind[row["kind"]][verdict] += 1
            pairs[row["pair"]].append(verdict)
            selections[row["id"]] = verdict
        results[arm] = dict(total=counts, by_kind=by_kind, proposals=selections, stages=stages,
                            pairs_passed=sum(sorted(p) == ["tn", "tp"] for p in pairs.values()),
                            cost=cost(decisions.values()))
    return results


if __name__ == "__main__":
    out = Path(sys.argv[1])
    gate.audit.write(out/"summary.json", {"dev": dev(out/"dev"), "fresh": fresh(out/"fresh")})
