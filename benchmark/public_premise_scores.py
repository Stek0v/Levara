"""Recompute paired results for the 156 frozen questions. Export blind excerpt packets before publishing totals."""

import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path
from zipfile import ZipFile

from . import public_premise_check as verifier
from .factual_answer_quality import digest
from .public_reader import ARMS, fingerprint, packet, selection_valid

HERE = Path(__file__).parent
PUBLISHED = {"answer", "conflict"}


def read(path):
    return json.loads(path.read_bytes())


def require(condition, label):
    if not condition:
        raise ValueError(f"mismatch or missing value: {label}")


def status(row):
    return row["reply"]["status"] if row["valid"] else "invalid"


def measures(state, missing, grades):
    published = state in PUBLISHED
    return Counter(
        published=int(published),
        proper_refusal=int(missing and state == "unknown"),
        false_refusal=int(not missing and state == "unknown"),
        incorrect_publication=int(missing and published),
        invalid=int(state == "invalid"),
        strict=grades["strict"] if published else int(missing and state == "unknown"),
        meaning=grades.get("meaning", 0) if published else 0,
        record_proof=grades.get("proof", 0) if published else 0,
    )


def compare(base, previous, run, audit, partial=False):
    """Return scores and remaining blinded packets. Partial mode deliberately omits scores."""
    with ZipFile(HERE / "public_recheck.zip") as archive:
        frozen_hashes = json.load(archive.open("sha256.json"))
    with ZipFile(HERE / "public_citation_results.zip") as archive:
        require(
            digest(previous) == json.load(archive.open("sha256.json"))["summary.json"],
            previous,
        )
    require(
        digest(base / "analysis.json") == frozen_hashes["analysis.json"], "analysis"
    )
    original = {r["qid"]: r for r in read(base / "analysis.json")["rows"]}
    prior = {(r["qid"], r["arm"]): r for r in read(previous)["rows"]}
    require(len(original) == 156 and len(prior) == 312, "reference coverage")
    manifest = read(run / "manifest.json")
    require(manifest["checker_sha256"] == digest(verifier.__file__), "checker revision")
    groups = defaultdict(lambda: defaultdict(Counter))
    rows, waiting, hashes = [], {}, []
    for cohort, size in (("run", 96), ("extra", 60)):
        cases_path = base / cohort / "cases.json"
        cases = read(cases_path)
        require(
            len(cases) == size
            and digest(cases_path) == frozen_hashes[f"{cohort}/cases.json"]
            and fingerprint(cases) == manifest["runs"][cohort]["cases_sha256"],
            cohort,
        )
        expected = {f"{i:04}-{arm}.json" for i in range(size) for arm in ARMS}
        observed = {p.name for p in (run / cohort).glob("*.json")}
        require(
            observed <= expected if partial else observed == expected,
            f"{cohort} candidate paths",
        )
        for i, case in enumerate(cases):
            key, group = case["qid"], case["group"]
            was = original.pop(key)
            require(
                (cohort, group, case["dataset"])
                == (was["cohort"], was["group"], was["dataset"]),
                key,
            )
            missing = group == "abstention"
            for arm in ARMS:
                ref = prior.pop((key, arm))
                rel = Path(cohort) / f"{i:04}-{arm}.json"
                old = read(base / rel)
                hashes.append(digest(base / rel))
                require(hashes[-1] == frozen_hashes[str(rel)], rel)
                if rel.name not in observed:
                    continue
                new = read(run / rel)
                body = packet(case, arm)
                require(
                    new["draft_sha256"] == hashes[-1]
                    and new["identity"]
                    == old["identity"]
                    == dict(qid=key, arm=arm, dataset=case["dataset"])
                    and new["context_sha256"]
                    == old["context_sha256"]
                    == fingerprint(body),
                    rel,
                )
                before, after = status(old), status(new)
                require(
                    ref["before"] == before
                    and ref["cohort"] == cohort
                    and ref["group"] == group,
                    rel,
                )
                trace = new["trace"]
                require(trace["model"] == manifest["model"], rel)
                quotes = []
                if before in PUBLISHED:
                    outcome, quotes = verifier.replay_trace(body, old["reply"], trace)
                    require(trace["quotes"] == quotes, rel)
                    target = {
                        "accepted": before,
                        "unsupported": "unknown",
                        "technical_error": "invalid",
                    }
                    require(
                        outcome == trace["outcome"] and target[outcome] == after, rel
                    )
                    require(json.loads(new["raw"]) == new["reply"], rel)
                    if outcome == "technical_error":
                        require(new["reply"] is None, rel)
                else:
                    require(
                        trace["outcome"] == "unchanged_" + before
                        and all(
                            new[k] == old[k] for k in ("reply", "valid", "raw", "stop")
                        ),
                        rel,
                    )
                if new["valid"]:
                    require(
                        selection_valid(
                            new["reply"], [r["key"] for r in body["records"]]
                        ),
                        rel,
                    )
                grades = was[arm]
                scores = {
                    label: measures(state, missing, grades)
                    for label, state in (
                        ("base", before),
                        ("previous", ref["after"]),
                        ("new", after),
                    )
                }
                scores["previous"]["excerpt_proof"] = ref["counts"].get(
                    "new_excerpt_proof", 0
                )
                scores["new"]["excerpt_proof"] = 0
                blind_id = None
                if after in PUBLISHED:
                    require(new["reply"] == old["reply"], rel)
                    selected = set(old["reply"]["source_keys"])
                    records = {r["key"]: r["value"] for r in body["records"]}
                    require(
                        {q["key"] for q in quotes} == selected
                        and all(
                            q["text"].strip() and q["text"] in records[q["key"]]
                            for q in quotes
                        ),
                        rel,
                    )
                    if scores["new"]["meaning"]:
                        payload = dict(
                            question=case["question"],
                            date=case["question_date"],
                            answer=new["reply"]["answer"],
                            references=case["answers"],
                            quotes=quotes,
                            enclosing={k: records[k] for k in sorted(selected)},
                        )
                        blind_id = fingerprint(payload)
                        if blind_id in audit:
                            decision = audit[blind_id]
                            require(
                                type(decision["supported"]) is bool
                                and isinstance(decision["reason"], str)
                                and decision["reason"].strip(),
                                blind_id,
                            )
                            scores["new"]["excerpt_proof"] = int(decision["supported"])
                        else:
                            waiting[blind_id] = payload
                for name in ("all", group, f"{case['dataset']}/{group}"):
                    totals = groups[f"{cohort}/{arm}/{name}"]
                    totals["denominator"].update(
                        n=1, missing=int(missing), answerable=int(not missing)
                    )
                    for label, values in scores.items():
                        totals[label].update(values)
                rows.append(
                    dict(
                        qid=key,
                        arm=arm,
                        cohort=cohort,
                        dataset=case["dataset"],
                        group=group,
                        before=before,
                        previous=ref["after"],
                        after=after,
                        outcome=trace["outcome"],
                        audit_id=blind_id,
                        scores=scores,
                    )
                )
    require(
        not original and not prior and fingerprint(hashes) == manifest["drafts_sha256"],
        "frozen drafts",
    )
    return (None if partial or waiting else dict(rows=rows, groups=groups)), waiting


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "previous", "run", "audit", "output", "pending"):
        cli.add_argument(name, type=Path)
    cli.add_argument(
        "--partial",
        action="store_true",
        help="only export missing audits for completed rows",
    )
    a = cli.parse_args()
    summary, pending = compare(
        a.base, a.previous, a.run, read(a.audit) if a.audit.exists() else {}, a.partial
    )
    a.pending.write_text(json.dumps(pending, ensure_ascii=False, sort_keys=True))
    if not a.partial:
        if pending:
            raise SystemExit(f"{len(pending)} excerpt decisions outstanding")
        a.output.write_text(json.dumps(summary, ensure_ascii=False, sort_keys=True))
