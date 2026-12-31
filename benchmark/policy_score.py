"""Frozen synthetic corpora and deterministic grading for delayed memory questions."""

import hashlib
import json
from pathlib import Path

if __package__:
    from .factual_answer_quality import normalize
else:
    from factual_answer_quality import normalize


SPLIT_COUNTS = {"seed": 12, "dev": 12, "sealed": 16}


def nonempty(value):
    return isinstance(value, str) and bool(value.strip())


def ids(value):
    return isinstance(value, list) and all(nonempty(i) for i in value) and len(set(value)) == len(value)


def validate_episode(episode):
    """Raise ValueError before either arm can consume an invalid gold label."""
    if not isinstance(episode, dict) or not all(nonempty(episode.get(k)) for k in ("id", "scope")):
        raise ValueError("invalid episode identity")
    sessions = episode.get("sessions")
    if not isinstance(sessions, list) or len(sessions) < 3:
        raise ValueError("expected at least three sessions")
    sources = {}
    for session in sessions:
        if not isinstance(session, dict) or not all(
            nonempty(session.get(k)) for k in ("source", "scope", "text")
        ):
            raise ValueError("invalid observation")
        source = session["source"]
        if source in sources:
            raise ValueError("duplicate observation ID")
        sources[source] = session

    questions = episode.get("questions")
    if not isinstance(questions, list) or not questions:
        raise ValueError("missing delayed questions")
    for question in questions:
        if not isinstance(question, dict) or not nonempty(question.get("query")):
            raise ValueError("invalid question")
        view, mode = question.get("view"), question.get("mode")
        if view not in ("current", "history") or mode not in ("answer", "unknown", "conflict"):
            raise ValueError("invalid question view or mode")
        aliases = question.get("aliases", [])
        if not ids(aliases) or "answer" not in question:
            raise ValueError("invalid answer labels")
        if mode == "answer":
            if not nonempty(question["answer"]):
                raise ValueError("missing expected value")
        elif question["answer"] is not None or aliases:
            raise ValueError("non-answer mode must have null value and no aliases")
        groups = question.get("evidence_sets")
        if not isinstance(groups, list) or not groups:
            raise ValueError("missing allowed evidence sets")
        scoped_ids = {k for k, s in sources.items() if s["scope"] == episode["scope"]}
        retired = question.get("retired_sources", [])
        if not ids(retired) or not scoped_ids.issuperset(retired):
            raise ValueError("invalid retired sources")
        for group in groups:
            if not ids(group) or not scoped_ids.issuperset(group):
                raise ValueError("invalid, missing or foreign gold evidence")
            if view == "current" and set(retired).intersection(group):
                raise ValueError("retired source in current gold")
            if (mode == "unknown") != (not group) or (mode == "conflict" and len(group) < 2):
                raise ValueError("invalid gold evidence cardinality")


def load_corpora(manifest_path):
    """Read each referenced file once so the parsed bytes are the ones hashed."""
    path = Path(manifest_path)
    manifest = json.loads(path.read_bytes())
    specs = manifest.get("corpora") if isinstance(manifest, dict) else None
    if not isinstance(specs, dict) or specs.keys() != SPLIT_COUNTS.keys():
        raise ValueError("manifest must declare seed, dev and sealed corpora")
    seen_ids, scope_splits, result = set(), {}, {}
    for split, expected_count in SPLIT_COUNTS.items():
        spec = specs[split]
        if not isinstance(spec, dict) or not nonempty(spec.get("path")) or Path(spec["path"]).is_absolute():
            raise ValueError(f"{split}: expected a relative corpus path")
        raw = (path.parent / spec["path"]).read_bytes()
        if hashlib.sha256(raw).hexdigest() != spec.get("sha256"):
            raise ValueError(f"{split}: corpus digest mismatch")
        rows = []
        for line_no, line in enumerate(raw.decode("utf-8").splitlines(), 1):
            try:
                episode = json.loads(line)
                validate_episode(episode)
            except ValueError as exc:
                raise ValueError(f"{split} line {line_no}: {exc}") from exc
            if episode["id"] in seen_ids:
                raise ValueError(f"{split} line {line_no}: duplicate episode ID")
            seen_ids.add(episode["id"])
            scopes = {episode["scope"], *(s["scope"] for s in episode["sessions"])}
            if any(scope_splits.setdefault(scope, split) != split for scope in scopes):
                raise ValueError(f"{split} line {line_no}: project appears in another split")
            rows.append(episode)
        if len(rows) != expected_count:
            raise ValueError(f"{split}: expected {expected_count} histories, found {len(rows)}")
        result[split] = rows
    return result


def grade(episode, question, response, evidence):
    """Grade a reader against frozen source observations and the full retrieval."""
    errors = []
    if not isinstance(response, dict):
        response = {}
    schema_ok = response.keys() == {"status", "answer", "source_ids"} and ids(response.get("source_ids"))
    cited = set(response["source_ids"]) if ids(response.get("source_ids")) else set()
    allowed = any(cited == set(group) for group in question["evidence_sets"])
    status_ok = response.get("status") == question["mode"]
    if question["mode"] == "answer":
        value = response.get("answer")
        variants = [question["answer"], *question.get("aliases", [])]
        value_ok = isinstance(value, str) and normalize(value) in {normalize(v) for v in variants}
    else:
        value_ok = "answer" in response and response["answer"] is None

    sources = {s["source"]: s for s in episode["sessions"]}
    scope_ok = True
    evidence_valid = isinstance(evidence, list)
    available = {}
    for row in evidence if evidence_valid else ():
        if not isinstance(row, dict):
            evidence_valid = False
            scope_ok = False
            continue
        source = row.get("source")
        original = sources.get(source) if nonempty(source) else None
        if row.get("scope") != episode["scope"] or (original and original["scope"] != episode["scope"]):
            scope_ok = False
        active = row.get("active")
        if not original or original["text"] != row.get("text") or type(active) is not bool:
            evidence_valid = False
            continue
        if source in available and available[source] != active:
            evidence_valid = False
        available[source] = active
    evidence_ok = evidence_valid and ids(response.get("source_ids")) and allowed and cited.issubset(available)
    # Frozen evidence sets identify the correct timepoint even when the writer
    # incorrectly kept the superseded source active in the actual memory bank.
    temporal_ok = allowed
    if question["view"] == "current" and cited:
        temporal_ok = allowed and all(available.get(i) is True for i in cited)
        if any(available.get(i) is False for i in cited) or cited.intersection(
            question.get("retired_sources", [])
        ):
            errors.append("retired_citation_as_current")
    if not schema_ok:
        errors.append("invalid_response_schema")
    if not scope_ok:
        errors.append("foreign_or_unscoped_retrieval")
    if not evidence_valid:
        errors.append("invalid_retrieval_evidence")
    if not evidence_ok:
        errors.append("incorrect_evidence")
    if not temporal_ok:
        errors.append("unsupported_timepoint")
    if not status_ok:
        errors.append("incorrect_status")
    if not value_ok:
        errors.append("incorrect_value")
    return {
        "passed": not errors,
        "scope_ok": scope_ok,
        "temporal_ok": temporal_ok,
        "evidence_ok": evidence_ok,
        "status_ok": status_ok,
        "value_ok": value_ok,
        "errors": errors,
    }
