"""Paired counts from the frozen baseline, verifier outputs and an audit of published excerpts."""

from collections import Counter, defaultdict
import argparse
import json
from pathlib import Path

from . import public_citation_check as verifier
from .factual_answer_quality import digest
from .public_reader import ARMS, fingerprint, packet, selection_valid


def read(path):
    return json.loads(path.read_bytes())


def score(base, run, audit):
    baseline = {r["qid"]: r for r in read(base / "analysis.json")["rows"]}
    manifest = read(run / "manifest.json")
    if manifest["checker_sha256"] != digest(verifier.__file__):
        raise ValueError("verifier revision mismatch")
    groups = defaultdict(Counter)
    rows, waiting, hashes = [], {}, []
    for cohort in ("run", "extra"):
        cases = read(base / cohort / "cases.json")
        assert fingerprint(cases) == manifest["runs"][cohort]["cases_sha256"]
        for index, c in enumerate(cases):
            key = c["qid"]
            was = baseline.pop(key)
            assert (was["cohort"], was["dataset"], was["group"]) == (
                cohort,
                c["dataset"],
                c["group"],
            )
            for arm in ARMS:
                rel = Path(cohort) / f"{index:04}-{arm}.json"
                old = read(base / rel)
                row = read(run / rel)
                hashes.append(digest(base / rel))
                assert row["draft_sha256"] == hashes[-1] and row["identity"] == old[
                    "identity"
                ] == {"qid": key, "arm": arm, "dataset": c["dataset"]}
                assert (
                    row["context_sha256"]
                    == old["context_sha256"]
                    == fingerprint(packet(c, arm))
                )
                before = old["reply"]["status"] if old["valid"] else "invalid"
                after = row["reply"]["status"] if row["valid"] else "invalid"
                if row["valid"]:
                    assert selection_valid(row["reply"], [r["key"] for r in c[arm]])
                if before in {"unknown", "invalid"}:
                    assert after == before
                trace = row["trace"]
                eligible = before in {"answer", "conflict"}
                if not eligible:
                    assert trace["outcome"] == "unchanged_" + before
                elif trace["outcome"] == "technical_error":
                    assert after == "invalid" and trace["error"]
                else:
                    spans, _, _ = verifier.review_request(packet(c, arm), old["reply"])
                    decision = json.loads(
                        trace["response"], object_pairs_hook=verifier.unique_keys
                    )
                    passed, checks, quotes = verifier.interpret(decision, spans)
                    assert trace["checks"] == checks and trace["quotes"] == quotes
                    assert trace["outcome"] == ("accepted" if passed else "unsupported")
                    assert after == (before if passed else "unknown")
                missing = c["group"] == "abstention"
                count = Counter(n=1, eligible=int(eligible), missing=int(missing))
                for label, status in (("base", before), ("new", after)):
                    count[label + "_unsupported_question_refusal"] = int(
                        status == "unknown" and missing
                    )
                    count[label + "_false_refusal"] = int(
                        status == "unknown" and not missing
                    )
                    count[label + "_incorrect_publication"] = int(
                        status in {"answer", "conflict"} and missing
                    )
                    count[label + "_invalid"] = int(status == "invalid")
                published = after in {"answer", "conflict"}
                count["published"] = int(published)
                count["base_strict"] = was[arm]["strict"]
                count["new_strict"] = int(
                    was[arm]["strict"] if published else missing and after == "unknown"
                )
                count["base_meaning"] = was[arm].get("meaning", 0)
                count["new_meaning"] = count["base_meaning"] if published else 0
                count["base_proof"] = was[arm].get("proof", 0)
                count["retained_record_proof"] = count["base_proof"] if published else 0
                if published:
                    assert row["reply"] == old["reply"]
                    fragments = row["trace"]["quotes"]
                    selected = set(old["reply"]["source_keys"])
                    records = {r["key"]: r["value"] for r in c[arm]}
                    assert {f["key"] for f in fragments} == selected and all(
                        f["text"].strip() and f["text"] in records[f["key"]]
                        for f in fragments
                    )
                    if count["new_meaning"]:
                        payload = dict(
                            question=c["question"],
                            date=c["question_date"],
                            answer=row["reply"]["answer"],
                            references=c["answers"],
                            quotes=fragments,
                            enclosing={k: records[k] for k in sorted(selected)},
                        )
                        blind_id = fingerprint(payload)
                        if blind_id in audit:
                            decision = audit[blind_id]
                            if (
                                type(decision["supported"]) is not bool
                                or not decision["reason"].strip()
                            ):
                                raise ValueError(
                                    f"invalid audit decision for {blind_id}"
                                )
                            count["new_excerpt_proof"] = int(decision["supported"])
                        else:
                            waiting[blind_id] = payload
                for group in ("all", c["group"]):
                    groups[f"{cohort}/{arm}/{group}"].update(count)
                rows.append(
                    dict(
                        qid=key,
                        arm=arm,
                        cohort=cohort,
                        group=c["group"],
                        before=before,
                        after=after,
                        outcome=row["trace"]["outcome"],
                        counts=dict(count),
                    )
                )
    assert not baseline and fingerprint(hashes) == manifest["drafts_sha256"]
    return dict(rows=rows, groups=groups), waiting


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "run", "audit", "output", "pending"):
        cli.add_argument(name, type=Path)
    a = cli.parse_args()
    summary, waiting = score(a.base, a.run, read(a.audit) if a.audit.exists() else {})
    a.pending.write_text(json.dumps(waiting, ensure_ascii=False, sort_keys=True))
    if waiting:
        raise SystemExit(f"{len(waiting)} excerpt decisions outstanding")
    a.output.write_text(json.dumps(summary, ensure_ascii=False, sort_keys=True))
