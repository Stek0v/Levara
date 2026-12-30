"""Audit a new final verdict on the fixed 156 questions and the archived selectors."""

import argparse
from collections import Counter, defaultdict
from contextlib import ExitStack
from hashlib import sha256
import json
from pathlib import Path
from zipfile import ZipFile

from .factual_answer_quality import digest
from .public_premise_scores import HERE, PUBLISHED, measures, read, require, status
from .public_reader import ARMS, fingerprint, packet, selection_valid

POLICIES = ("base", "citation", "premise", "new")


def signed_json(archive, hashes, member):
    raw = archive.read(member)
    require(sha256(raw).hexdigest() == hashes[member], member)
    return json.loads(raw)


def merge_audit(current, extra):
    for key, decision in extra.items():
        require(
            type(decision["supported"]) is bool
            and isinstance(decision["reason"], str)
            and decision["reason"].strip(),
            key,
        )
        if key in current:
            require(
                current[key]["supported"] == decision["supported"],
                "conflicting audit " + key,
            )
        else:
            current[key] = decision


def verified_status(checker, body, old, target, frozen, model):
    before, after = status(old), status(target)
    trace = target["trace"]
    require(
        type(target["valid"]) is bool and trace["model"] == model, "candidate envelope"
    )
    if before not in PUBLISHED:
        require(
            trace["outcome"] == "unchanged_" + before
            and not trace["quotes"]
            and not trace["steps"]
            and all(target[k] == old[k] for k in ("valid", "stop", "reply", "raw")),
            "changed initial refusal/error",
        )
        return after, []
    count = len(old["reply"]["source_keys"])
    # The archived single-premise selector completed for every eligible draft in this experiment.
    previous = frozen["trace"]
    require(
        len(previous["steps"]) == count + 1
        and trace["steps"][:count] == previous["steps"][:count],
        "changed selector receipts",
    )
    outcome, quotes = checker.replay_trace(body, old["reply"], trace)
    require(quotes == previous["quotes"] == trace["quotes"], "changed selected quotes")
    require(
        trace["outcome"] == outcome and json.loads(target["raw"]) == target["reply"],
        "final reply trace",
    )
    if outcome == "technical_error":
        require(
            not target["valid"] and target["reply"] is None, "published technical error"
        )
    else:
        require(
            target["valid"]
            and target["stop"] == "stop"
            and selection_valid(target["reply"], [r["key"] for r in body["records"]]),
            "invalid final status",
        )
        if outcome == "accepted":
            require(
                target["reply"] == old["reply"] and quotes, "changed published draft"
            )
        else:
            require(outcome == "unsupported" and after == "unknown", "bad refusal")
    return after, quotes


def blind_packet(case, old, quotes, arm):
    records = {r["key"]: r["value"] for r in case[arm]}
    return dict(
        question=case["question"],
        date=case["question_date"],
        answer=old["reply"]["answer"],
        references=case["answers"],
        quotes=quotes,
        enclosing={k: records[k] for k in sorted(old["reply"]["source_keys"])},
    )


def compare(base, run, audit, partial=False, *, value_link=False):
    if value_link:
        from . import public_link_check as checker
    else:
        from . import public_final_verdict as checker

    manifest = read(run / "manifest.json")
    require(manifest["checker_sha256"] == digest(checker.__file__), "checker revision")
    groups = defaultdict(lambda: defaultdict(Counter))
    rows, waiting, judgments, hashes = [], {}, {}, []
    with ExitStack() as stack:

        def archive(name):
            z = stack.enter_context(ZipFile(HERE / name))
            return z, json.loads(z.read("sha256.json"))

        _, frozen_base = archive("public_recheck.zip")
        citation, citation_hashes = archive("public_citation_results.zip")
        premise, premise_hashes = archive("public_premise_results.zip")
        previous_manifest = signed_json(
            premise, premise_hashes, "candidate/manifest.json"
        )
        require(
            manifest["source_archive_sha256"]
            == digest(HERE / "public_premise_results.zip")
            and all(
                manifest[k] == previous_manifest[k]
                for k in ("runs", "weights", "model", "drafts_sha256")
            ),
            "changed source archive, cases, drafts or model weights",
        )
        refs = signed_json(premise, premise_hashes, "summary.json")["rows"]
        prior = {(r["qid"], r["arm"]): r for r in refs}
        require(len(refs) == len(prior) == 312, "reference coverage")
        merge_audit(judgments, signed_json(citation, citation_hashes, "audit.json"))
        merge_audit(judgments, signed_json(premise, premise_hashes, "audit.json"))
        if value_link:
            previous, checked_hashes = archive("public_verdict_results.zip")
            merge_audit(judgments, signed_json(previous, checked_hashes, "audit.json"))
        merge_audit(judgments, audit)
        require(
            digest(base / "analysis.json") == frozen_base["analysis.json"], "analysis"
        )
        grades = {r["qid"]: r for r in read(base / "analysis.json")["rows"]}
        require(len(grades) == 156, "unique cases")
        for cohort, size in (("run", 96), ("extra", 60)):
            cases_path = base / cohort / "cases.json"
            cases = read(cases_path)
            require(
                len(cases) == size
                and digest(cases_path) == frozen_base[f"{cohort}/cases.json"]
                and fingerprint(cases) == manifest["runs"][cohort]["cases_sha256"],
                cohort,
            )
            expected = {f"{i:04}-{arm}.json" for i in range(size) for arm in ARMS}
            observed = {p.name for p in (run / cohort).glob("*.json")}
            require(
                observed <= expected if partial else observed == expected,
                f"{cohort} output coverage",
            )
            for i, case in enumerate(cases):
                key, group, ds = case["qid"], case["group"], case["dataset"]
                missing = group == "abstention"
                gold = grades.pop(key)
                require(
                    (cohort, group, ds)
                    == (gold["cohort"], gold["group"], gold["dataset"]),
                    key,
                )
                for arm in ARMS:
                    rel = Path(cohort) / f"{i:04}-{arm}.json"
                    label = str(rel)
                    ref = prior.pop((key, arm))
                    hashes.append(digest(base / rel))
                    require(hashes[-1] == frozen_base[label], rel)
                    if rel.name not in observed:
                        continue
                    old = read(base / rel)
                    new = read(run / rel)
                    frozen = signed_json(premise, premise_hashes, "candidate/" + label)
                    body = packet(case, arm)
                    require(
                        new["identity"]
                        == old["identity"]
                        == frozen["identity"]
                        == dict(qid=key, arm=arm, dataset=ds)
                        and new["draft_sha256"] == frozen["draft_sha256"] == hashes[-1]
                        and new["context_sha256"]
                        == frozen["context_sha256"]
                        == old["context_sha256"]
                        == fingerprint(body)
                        and ref["before"] == status(old)
                        and ref["after"] == status(frozen),
                        rel,
                    )
                    after, quotes = verified_status(
                        checker, body, old, new, frozen, manifest["model"]
                    )
                    scores = {
                        k: dict(ref["scores"][prev])
                        for k, prev in (
                            ("base", "base"),
                            ("citation", "previous"),
                            ("premise", "new"),
                        )
                    }
                    scores["new"] = measures(after, missing, gold[arm])
                    blind_id = None
                    proof = 0
                    if scores["new"]["meaning"]:
                        item = blind_packet(case, old, quotes, arm)
                        blind_id = fingerprint(item)
                        if blind_id in judgments:
                            proof = int(judgments[blind_id]["supported"])
                        else:
                            waiting[blind_id] = item
                    scores["new"]["excerpt_proof"] = proof
                    for metrics in scores.values():
                        metrics["published_without_record_proof"] = (
                            metrics["published"] - metrics["record_proof"]
                        )
                        if "excerpt_proof" in metrics:
                            metrics["published_without_excerpt_proof"] = (
                                metrics["published"] - metrics["excerpt_proof"]
                            )
                    rows.append(
                        dict(
                            qid=key,
                            arm=arm,
                            dataset=ds,
                            group=group,
                            cohort=cohort,
                            before=status(old),
                            previous=ref["previous"],
                            premise=ref["after"],
                            after=after,
                            outcome=new["trace"]["outcome"],
                            audit_id=blind_id,
                            scores=scores,
                        )
                    )
                    for stratum in (
                        f"{cohort}/{arm}/all",
                        f"all/{arm}/all",
                        f"{cohort}/{arm}/{ds}/{group}",
                    ):
                        total = groups[stratum]
                        total["denominator"].update(
                            n=1, missing=int(missing), answerable=int(not missing)
                        )
                        for policy in POLICIES:
                            total[policy].update(scores[policy])
                        for metric, was in scores["premise"].items():
                            change = scores["new"][metric] - was
                            total["gained_vs_premise"][metric] += int(change > 0)
                            total["lost_vs_premise"][metric] += int(change < 0)
    require(
        not prior and not grades and fingerprint(hashes) == manifest["drafts_sha256"],
        "frozen identities",
    )
    if partial or waiting:
        return None, waiting
    real = groups["all/retrieved/all"]
    require(
        real["denominator"] == dict(n=156, missing=32, answerable=124),
        "MCP denominator",
    )
    gate = {policy: (real[policy]["proper_refusal"] >= 25) for policy in POLICIES}
    gain = real["new"]["excerpt_proof"] - real["premise"]["excerpt_proof"]
    return dict(
        groups=groups,
        rows=rows,
        gate=dict(
            required=25,
            unanswerable=32,
            passes=gate,
            excerpt_gain_vs_premise=gain,
            improved_at_gate=gate["new"] and gain > 0,
        ),
    ), {}


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "run", "audit", "output", "pending"):
        cli.add_argument(name, type=Path)
    cli.add_argument(
        "--partial",
        action="store_true",
        help="export blind packets for completed outputs only",
    )
    cli.add_argument(
        "--value-link",
        action="store_true",
        help="Replay the separate value and evidence binding checks",
    )
    args = cli.parse_args()
    summary, waiting = compare(
        args.base,
        args.run,
        read(args.audit) if args.audit.exists() else {},
        args.partial,
        value_link=args.value_link,
    )
    args.pending.write_text(json.dumps(waiting, ensure_ascii=False, sort_keys=True))
    if not args.partial:
        if waiting:
            raise SystemExit(f"{len(waiting)} excerpt audits outstanding")
        args.output.write_text(json.dumps(summary, ensure_ascii=False, sort_keys=True))
