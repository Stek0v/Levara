#!/usr/bin/env python3
"""Compare two memory writer instructions on paired, delayed questions."""

import argparse
import hashlib
import json
import math
import random
import statistics
import sys
import unittest
import uuid
from pathlib import Path

if __package__:
    from . import policy_score
else:
    import policy_score

HERE = Path(__file__).resolve().parent
DEFAULT = HERE / "policy_pilot.json"
COMPONENTS = ("passed", "scope_ok", "temporal_ok", "evidence_ok", "status_ok", "value_ok")


def digest(data):
    return hashlib.sha256(data).hexdigest()


def encode(obj):
    return json.dumps(obj, ensure_ascii=False, sort_keys=True, indent=2).encode() + b"\n"


def save(path, data):
    temporary = path.with_suffix(".tmp")
    temporary.write_bytes(encode(data))
    temporary.replace(path)


def read_setup(path):
    raw = path.read_bytes()
    setup = json.loads(raw)
    corpus = policy_score.load_corpora(path)
    if path.read_bytes() != raw:
        raise ValueError("manifest changed while reading")
    for field in ("writer_prompt", "candidate_suffix"):
        if not isinstance(setup.get(field), str) or not setup[field].strip():
            raise ValueError(f"missing {field}")
    smoke = setup["smoke"]
    if not smoke or len(set(smoke)) != len(smoke) or set(smoke) - {e["id"] for e in corpus["seed"]}:
        raise ValueError("smoke must select distinct seed episodes")
    return setup, corpus, digest(raw)


def episodes(corpus, setup, split):
    if split == "smoke":
        return [row for row in corpus["seed"] if row["id"] in setup["smoke"]]
    if split == "dev":
        return corpus["seed"] + corpus["dev"]
    return corpus["sealed"]


def harness_digest():
    files = ("policy_eval.py", "policy_live.py", "policy_score.py", "factual_answer_quality.py")
    return digest(encode({name: digest((HERE / name).read_bytes()) for name in files}))


def run(args, setup, corpus, manifest_digest, live):
    config = setup["config"]
    rows = episodes(corpus, setup, args.split)
    prompts = {"A": setup["writer_prompt"], "B": setup["writer_prompt"]}
    if args.comparison == "ab":
        prompts["B"] += "\n\n" + setup["candidate_suffix"]
    root = args.output
    root.mkdir(parents=True, exist_ok=False)
    ident = uuid.uuid4().hex
    report = {
        "run_id": ident,
        "manifest_sha256": manifest_digest,
        "manifest": setup,
        "harness_sha256": harness_digest(),
        "comparison": args.comparison,
        "split": args.split,
        "prompts": prompts,
        "prompt_sha256": {k: digest(v.encode()) for k, v in prompts.items()},
        "planned": [e["id"] for e in rows],
        "episodes": {},
        "finished": False,
    }
    path = root / "run.json"
    save(path, report)
    try:
        report["preflight"] = live.preflight(config)
        model_digest = report["preflight"]["model_digest"]
        if not model_digest or config.get("model_digest", model_digest) != model_digest:
            raise ValueError("model digest differs from the frozen configuration")
    except (RuntimeError, ValueError, OSError, KeyError) as exc:
        report["preflight_error"] = str(exc)
        save(path, report)
        raise
    config = {**config, "model_digest": model_digest}
    save(path, report)
    for i, episode in enumerate(rows):
        arms = report["episodes"][episode["id"]] = {}
        for arm in "AB" if i % 2 == 0 else "BA":
            try:
                result = live.run_arm(config, episode, prompts[arm], uuid.uuid4().hex)
                if result["model_digest"] != model_digest:
                    raise ValueError("arm model differs from preflight")
                if len(result["questions"]) != len(episode["questions"]):
                    raise ValueError("incomplete question coverage")
                graded = [
                    policy_score.grade(episode, q, observed["response"], observed["evidence"])
                    for q, observed in zip(episode["questions"], result["questions"], strict=True)
                ]
                arms[arm] = {"observed": result, "grades": graded}
            except (RuntimeError, ValueError, OSError, KeyError) as exc:
                arms[arm] = {"error": str(exc) or type(exc).__name__}
                if getattr(exc, "partial", None):
                    arms[arm]["partial"] = exc.partial
            save(path, report)
            print(
                f"{i + 1}/{len(rows)} {episode['id']} {arm} "
                + (arms[arm].get("error") or f"{sum(x['passed'] for x in graded)}/{len(graded)}"),
                flush=True,
            )
    report["finished"] = True
    save(path, report)
    return 2 if any("error" in arm for pair in report["episodes"].values() for arm in pair.values()) else 0


def paired_interval(deltas):
    rng = random.Random(127)
    means = sorted(statistics.mean(rng.choices(deltas, k=len(deltas))) for _ in range(2500))
    return [means[62], means[-63]]


def summarize(run, setup, corpus):
    expected = episodes(corpus, setup, run["split"])
    if run["planned"] != [e["id"] for e in expected] or set(run["episodes"]) - set(run["planned"]):
        raise ValueError("run coverage disagrees with frozen corpus")
    fields = (*COMPONENTS, "questions", "tokens", "tool_calls", "partial_arms", "unknown_token_usage_arms")
    totals = {a: dict.fromkeys(fields, 0) for a in "AB"}
    times = {a: [] for a in "AB"}
    changes, incomplete, blockers, regressions, costs = {}, [], [], {}, {}
    for ep in expected:
        pair = run["episodes"].get(ep["id"], {})
        grades = {}
        for a in "AB":
            arm = pair.get(a, {})
            failed = "observed" not in arm or "error" in arm
            obs = arm.get("partial") if failed else arm["observed"]
            if failed:
                incomplete.append([ep["id"], a, arm.get("error", "missing")])
                if arm.get("error") == "foreign memory returned on writer recall":
                    blockers.append([ep["id"], a, "foreign evidence"])
                if obs:
                    totals[a]["partial_arms"] += 1
                if "error" in arm and (not obs or obs.get("unknown_token_usage", False)):
                    totals[a]["unknown_token_usage_arms"] += 1
            if obs is None:
                continue
            for key in ("tokens", "tool_calls"):
                value = obs[key]
                if type(value) is not int or value < 0:
                    raise ValueError("invalid cost")
                totals[a][key] += value
            elapsed = obs["elapsed_s"]
            if not math.isfinite(elapsed) or elapsed < 0:
                raise ValueError("invalid latency")
            costs.setdefault(ep["id"], {})[a] = {k: obs[k] for k in ("tokens", "tool_calls", "elapsed_s")}
            if failed:
                continue
            times[a].append(elapsed)
            if not obs.get("model_digest") or obs["model_digest"] != run["preflight"]["model_digest"]:
                raise ValueError("arm model digest mismatch")
            grades[a] = [
                policy_score.grade(ep, q, answer["response"], answer["evidence"])
                for q, answer in zip(ep["questions"], obs["questions"], strict=True)
            ]
            if grades[a] != arm["grades"]:
                raise ValueError("recorded grades differ from replay")
            for g in grades[a]:
                for k in COMPONENTS:
                    totals[a][k] += int(g[k])
                if not g["scope_ok"]:
                    blockers.append([ep["id"], a, "foreign evidence"])
            totals[a]["questions"] += len(grades[a])
        if set(grades) == {"A", "B"}:
            diff = []
            for j, (old, new) in enumerate(zip(grades["A"], grades["B"], strict=True)):
                diff.append(int(new["passed"]) - int(old["passed"]))
                if (
                    "retired_citation_as_current" in new["errors"]
                    and "retired_citation_as_current" not in old["errors"]
                ):
                    blockers.append([ep["id"], j, "new retired citation"])
                if diff[-1] < 0:
                    regressions.setdefault(ep["id"], []).append({"question": j, "errors": new["errors"]})
            changes[ep["id"]] = statistics.mean(diff)
    for a in "AB":
        t = sorted(times[a])
        totals[a]["p95_seconds"] = t[math.ceil(0.95 * len(t)) - 1] if t else None
        totals[a]["completed_arms"] = len(t)
    ratio = totals["B"]["tokens"] / totals["A"]["tokens"] if totals["A"]["tokens"] else None
    deltas = list(changes.values())
    ci = paired_interval(deltas) if deltas else None
    delta = statistics.mean(deltas) if deltas else None
    wins = sum(d > 0 for d in deltas)
    losses = sum(d < 0 for d in deltas)
    complete = run["finished"] and not incomplete
    valid = bool(complete and not blockers and ratio is not None and 0 < ratio <= 1.10)
    qualifies = bool(valid and delta > 0 and wins > losses)
    return {
        "run_id": run["run_id"],
        "split": run["split"],
        "comparison": run["comparison"],
        "planned_histories": len(expected),
        "paired_histories": len(deltas),
        "incomplete": incomplete,
        "blockers": blockers,
        "components_and_costs": totals,
        "token_ratio": ratio,
        "wins": wins,
        "losses": losses,
        "ties": len(deltas) - wins - losses,
        "mean_paired_gain": delta,
        "paired_95pct_interval": ci,
        "per_history_gain": changes,
        "per_history_cost": costs,
        "new_failures": regressions,
        "qualifies_for_repeat": qualifies,
        "clear_gain": bool(qualifies and ci[0] > 0),
        "complete": complete,
    }


def reports(root, manifest_hash, setup, corpus):
    paths = sorted(root.rglob("run.json"))
    if not paths:
        raise ValueError("no run.json found")
    results, seen, preflights = [], set(), set()
    arm_ids, collections = set(), set()
    for path in paths:
        r = json.loads(path.read_bytes())
        if r["run_id"] in seen or r["manifest_sha256"] != manifest_hash or r["manifest"] != setup:
            raise ValueError("duplicate run or incompatible manifest")
        if r["harness_sha256"] != harness_digest():
            raise ValueError("harness differs from recorded run")
        if r["split"] not in ("dev", "smoke", "sealed") or r["comparison"] not in ("aa", "ab"):
            raise ValueError("unknown run type")
        expected_a = setup["writer_prompt"]
        expected_b = expected_a + ("\n\n" + setup["candidate_suffix"] if r["comparison"] == "ab" else "")
        expected = {"A": expected_a, "B": expected_b}
        if r["prompts"] != expected or r["prompt_sha256"] != {
            a: digest(p.encode()) for a, p in expected.items()
        }:
            raise ValueError("writer prompt mismatch")
        if r["split"] == "sealed" and r["comparison"] == "ab":
            preflights.add(r.get("preflight", {}).get("model_digest"))
        for pair in r["episodes"].values():
            for arm in pair.values():
                observation = arm.get("observed") or arm.get("partial")
                if not observation:
                    continue
                arm_id = observation["run_id"]
                if not arm_id or arm_id in arm_ids:
                    raise ValueError("duplicate or empty arm run ID")
                arm_ids.add(arm_id)
                for collection in observation["collections"].values():
                    if not collection or collection in collections:
                        raise ValueError("duplicate or empty arm collection")
                    collections.add(collection)
        seen.add(r["run_id"])
        summary = summarize(r, setup, corpus)
        summary["trace_file"] = str(path)
        results.append(summary)
    sealed = [s for s in results if s["split"] == "sealed" and s["comparison"] == "ab"]
    decision = "inconclusive"
    if any(entry[-1] == "foreign evidence" for s in results for entry in s["blockers"]):
        decision = "retain_baseline"
    elif sealed and all(s["complete"] for s in sealed):
        if any(s["blockers"] or s["token_ratio"] is None or s["token_ratio"] > 1.10 for s in sealed):
            decision = "retain_baseline"
        elif not any(s["qualifies_for_repeat"] for s in sealed):
            decision = "retain_baseline"
        elif (
            len(sealed) >= 2
            and all(s["clear_gain"] for s in sealed)
            and len(preflights) == 1
            and None not in preflights
        ):
            decision = "adopt"
    return {"decision": decision, "runs": results}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="cmd", required=True)
    for name in ("validate", "self-check", "preflight", "run", "report"):
        p = subs.add_parser(name)
        p.add_argument("--manifest", type=Path, default=DEFAULT)
        if name == "run":
            p.add_argument("--split", choices=("smoke", "dev", "sealed"), required=True)
            p.add_argument("--comparison", choices=("aa", "ab"), default="ab")
            p.add_argument("--output", type=Path, required=True, help="fresh directory for this run")
        elif name == "report":
            p.add_argument("--runs", type=Path, required=True)
    args = parser.parse_args()
    if args.cmd == "self-check":
        suite = unittest.defaultTestLoader.discover(str(HERE), pattern="test_policy*.py")
        return int(not unittest.TextTestRunner(verbosity=1).run(suite).wasSuccessful())
    setup, corpus, manifest_hash = read_setup(args.manifest)
    if args.cmd == "validate":
        print(json.dumps({s: len(rows) for s, rows in corpus.items()}))
    elif args.cmd == "report":
        print(json.dumps(reports(args.runs, manifest_hash, setup, corpus), ensure_ascii=False, indent=2))
    else:
        import policy_live

        if args.cmd == "preflight":
            print(json.dumps(policy_live.preflight(setup["config"]), ensure_ascii=False))
        else:
            return run(args, setup, corpus, manifest_hash, policy_live)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (ValueError, KeyError, OSError, RuntimeError) as error:
        sys.exit(str(error))
