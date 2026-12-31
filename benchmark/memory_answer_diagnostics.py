#!/usr/bin/env python3
"""Explain strict selected-citation results; report grounded quantity equivalents separately.

Inputs are a complete Ollama report, its frozen top-5 capture, adjacent gold.json
and the original fixture. No model or database is needed. Quantity support is
limited to single-source scalar answers with an explicitly recognized unit.
"""
import argparse
import json
import re
from collections import Counter
from decimal import Decimal
from pathlib import Path

if __package__:
    from . import factual_answer_quality as reader
    from .replay_memory_citations import replay
else:
    import factual_answer_quality as reader
    from replay_memory_citations import replay


# Keep case significant for symbols. Never convert between units or scales.
_UNITS = {
    "sample": "sample samples образец образца образцов",
    "token": "token tokens жетон жетона жетонов",
    "ms": "ms мс millisecond milliseconds миллисекунда миллисекунды миллисекунд",
    "s": "s с second seconds секунда секунды секунд",
    "min": "min minute minutes минута минуты минут",
    "h": "h hour hours час часа часов",
    "day": "day days день дня дней",
    "%": "%",
}
_ALIASES = {alias: unit for unit, spellings in _UNITS.items() for alias in spellings.split()}
for scale in ("тысяча", "тысячи", "тысяч", "тыс.", "thousand"):
    for unit in ("sample", "token"):
        for spelling in _UNITS[unit].split():
            _ALIASES[scale + " " + spelling] = "1000 " + unit

# Reject thousands separators, more than two decimal places and zero-padded identifiers.
_NUMBER = r"(?:0|[1-9][0-9]*)(?:[.,][0-9]{1,2})?"
_UNIT = "|".join(re.escape(alias) for alias in sorted(_ALIASES, key=len, reverse=True))
_QUANTITY = re.compile(rf"(?P<number>{_NUMBER})\s*(?P<unit>{_UNIT})\.?")
_TERMINAL_QUANTITY = re.compile(
    rf"(?<![\w.,:+/\-–−])(?<![0-9]\s){_QUANTITY.pattern}$"
)


def quantity_check(case, rendered, quote):
    """Return (within rubric, equivalent); the caller verifies evidence identity first."""
    if case["answer_mode"] != "answer" or len(case["expected_keys"]) != 1:
        return False, False
    text = " ".join(quote.split())
    evidence = _TERMINAL_QUANTITY.search(text)
    if not evidence:
        return False, False
    # Only a directly asserted scalar is in scope. A range endpoint, bound or
    # negated value can match the reference digits without asserting that value.
    prefix = text[:evidence.start()].casefold().rstrip()
    if (re.search(r"\b(?:не|нет|ни|около|примерно|до|not|no|never|approximately|about|under|over|at most|at least)\b", prefix)
            or (prefix and not re.search(r"\b(?:ровно|равен|равна|равно|составляет|в размере|содержит|задержка|exactly|equals|contains|is|latency)$", prefix))):
        return False, False
    magnitude = Decimal(evidence["number"].replace(",", "."))
    unit = _ALIASES[evidence["unit"]]
    question = reader.normalize(case["query"])
    gold_units = set()
    for expected in case["expected_answers"]:
        expected = " ".join(expected.split())
        label = _QUANTITY.fullmatch(expected)
        if label:
            if Decimal(label["number"].replace(",", ".")) == magnitude:
                gold_units.add(_ALIASES[label["unit"]])
        elif re.fullmatch(_NUMBER, expected) and Decimal(expected.replace(",", ".")) == magnitude:
            # A bare count has a unit only when the question explicitly asks for it.
            if unit in ("sample", "token") and any(
                re.search(rf"\b(?:сколько|how many) {re.escape(alias)}\b", question)
                for alias in _UNITS[unit].split()
            ):
                gold_units.add(unit)
    if unit not in gold_units:
        return False, False
    answer = _QUANTITY.fullmatch(" ".join(rendered["answer"].split()))
    return True, bool(answer and _ALIASES[answer["unit"]] == unit
                      and Decimal(answer["number"].replace(",", ".")) == magnitude)


def diagnose(reader_path, queries_path, fixture_path):
    queries = json.loads(queries_path.read_text())
    fixture = json.loads(fixture_path.read_text())
    gold = json.loads(queries_path.with_name("gold.json").read_text())
    if json.loads(reader_path.read_text()).get("citation_mode") != "selected":
        raise ValueError("expected a selected-citation reader report")
    # Reject changed inputs, partial runs, forged rendered citations or a changed strict verdict.
    verified = replay(queries_path, fixture_path, reader_path, queries["owner_id"])
    rows, first, overlaps = [], Counter(), Counter()
    for case, retrieved, graded in zip(fixture["cases"], queries["cases"], verified["cases"], strict=True):
        notes = {r["key"]: r for r in retrieved["results"][:5]}
        sufficient = all(k in notes and k in gold and reader.canonical(notes[k], gold[k])
                         for k in case["expected_keys"])
        gates = {"retrieval": sufficient, "status": graded["decision_correct"],
                 "selection": graded["sources_correct"], "citations": graded["citations_correct"],
                 "value": graded["exact_answer"]}
        failures = [gate for gate, passed in gates.items() if not passed]
        strict = graded["pass"]
        if strict != (not failures):
            raise ValueError(f"strict gates disagree with replay for {case['id']}")
        eligible = equivalent = False
        if all(gates[k] for k in ("retrieval", "status", "selection", "citations")) and len(graded["citations"]) == 1:
            eligible, equivalent = quantity_check(case, graded["rendered_answer"], graded["citations"][0]["quote"])
        first[failures[0] if failures else "pass"] += 1
        overlaps.update(failures)
        rows.append({"case_id": case["id"], "strict_pass": strict, "failed_gates": failures,
                     "quantity_eligible": eligible, "extra_quantity_equivalent": equivalent and not strict})
    return {**{k: verified[k] for k in ("fixture_sha256", "queries_sha256", "gold_sha256", "reader_sha256")},
            "questions": len(rows), "strict_passed": verified["selected_passed"],
            "quantity_eligible": sum(r["quantity_eligible"] for r in rows),
            "extra_quantity_equivalent": sum(r["extra_quantity_equivalent"] for r in rows),
            "first_failed_gate": dict(first), "overlapping_failures": dict(overlaps), "cases": rows}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reader", required=True, type=Path)
    parser.add_argument("--queries", required=True, type=Path)
    parser.add_argument("--fixture", type=Path, default=Path(__file__).with_name("factual_quality_cases.json"))
    parser.add_argument("--output", type=Path, help="New file for per-question diagnostics")
    args = parser.parse_args()
    report = diagnose(args.reader, args.queries, args.fixture)
    if args.output:
        with args.output.open("x") as stream:
            json.dump(report, stream, indent=2, ensure_ascii=False)
    print(json.dumps({k: v for k, v in report.items() if k != "cases"}, ensure_ascii=False))
