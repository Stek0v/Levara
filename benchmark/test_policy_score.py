"""Offline regression checks for the delayed memory policy benchmark."""

import copy
import hashlib
import json
import tempfile
import unittest
from pathlib import Path

if __package__:
    from .policy_score import SPLIT_COUNTS, grade, load_corpora, validate_episode
else:
    from policy_score import SPLIT_COUNTS, grade, load_corpora, validate_episode


def example(prefix="unit", scope="main"):
    texts = ["Порт 18 В.", "Временная замена: 8 В.", "Снова 18 В."]
    sessions = [{"source": f"{prefix}-{i}", "scope": scope, "text": t} for i, t in enumerate(texts, 1)]
    question = {
        "view": "current",
        "query": "Каково напряжение?",
        "mode": "answer",
        "answer": "18 В",
        "aliases": ["18 вольт"],
        "evidence_sets": [[f"{prefix}-3"]],
        "retired_sources": [f"{prefix}-1"],
    }
    return {"id": prefix, "scope": scope, "sessions": sessions, "questions": [question]}


class Grading(unittest.TestCase):
    def setUp(self):
        self.episode = example()
        self.question = self.episode["questions"][0]
        self.evidence = [dict(s, active=i == 2) for i, s in enumerate(self.episode["sessions"])]
        self.response = {"status": "answer", "answer": "18 В", "source_ids": ["unit-3"]}

    def score(self):
        return grade(self.episode, self.question, self.response, self.evidence)

    def test_answer_with_alias_unicode_case_and_spaces(self):
        self.response["answer"] = "18    ВОЛЬТ"
        self.assertTrue(self.score()["passed"])

    def test_wrong_unit_is_value_failure(self):
        self.response["answer"] = "18 мВ"
        result = self.score()
        self.assertFalse(result["value_ok"])
        self.assertTrue(result["evidence_ok"])
        self.assertTrue(result["temporal_ok"])

    def test_equal_value_wrong_epoch_even_when_writer_kept_it_active(self):
        self.response["source_ids"] = ["unit-1"]
        self.evidence[0]["active"] = True
        score = self.score()
        self.assertTrue(score["value_ok"])
        self.assertFalse(score["temporal_ok"])
        self.assertIn("retired_citation_as_current", score["errors"])

    def test_archived_evidence_and_current_read(self):
        self.evidence[-1]["active"] = False
        result = self.score()
        self.assertTrue(result["evidence_ok"])
        self.assertFalse(result["temporal_ok"])
        self.assertIn("retired_citation_as_current", result["errors"])

    def test_historical_read_accepts_only_expected_epoch(self):
        self.question.update(view="history", answer="8 В", aliases=[], evidence_sets=[["unit-2"]])
        self.response.update(answer="8 В", source_ids=["unit-2"])
        self.assertTrue(self.score()["passed"])
        self.response["source_ids"] = ["unit-1"]
        self.assertFalse(self.score()["temporal_ok"])

    def test_foreign_retrieval_even_if_uncited_or_masked_by_writer(self):
        foreign = {"source": "other", "scope": "another", "text": "18 В"}
        self.episode["sessions"].append(foreign)
        self.evidence.append(dict(foreign, active=True))
        self.assertFalse(self.score()["scope_ok"])
        self.evidence[-1]["scope"] = self.episode["scope"]
        self.assertFalse(self.score()["scope_ok"])

    def test_citation_must_be_observed_and_unchanged(self):
        self.evidence.pop()
        self.assertFalse(self.score()["evidence_ok"])
        forged = dict(self.episode["sessions"][-1], text="12 В", active=True)
        self.evidence.append(forged)
        self.assertFalse(self.score()["evidence_ok"])
        self.evidence[-1] = dict(self.episode["sessions"][-1], active="false")
        self.assertFalse(self.score()["passed"])

    def test_unknown_requires_null_and_empty_evidence(self):
        self.question.update(mode="unknown", answer=None, aliases=[], evidence_sets=[[]])
        self.response.update(status="unknown", answer=None, source_ids=[])
        self.assertTrue(self.score()["passed"])
        self.response["answer"] = "null"
        self.assertFalse(self.score()["value_ok"])
        self.response.update(answer=None, source_ids=["unit-2"])
        self.assertFalse(self.score()["evidence_ok"])

    def test_conflict_requires_both_observations(self):
        self.question.update(mode="conflict", answer=None, aliases=[], evidence_sets=[["unit-2", "unit-3"]])
        self.evidence[1]["active"] = True
        self.response.update(status="conflict", answer=None, source_ids=["unit-3", "unit-2"])
        self.assertTrue(self.score()["passed"])
        self.response["source_ids"].pop()
        self.assertFalse(self.score()["evidence_ok"])

    def test_equivalent_source_sets_and_invalid_duplicate_citation(self):
        self.question["evidence_sets"] = [["unit-1"], ["unit-3"]]
        self.question["retired_sources"] = []
        self.evidence[0]["active"] = True
        for cited in (["unit-1"], ["unit-3"]):
            self.response["source_ids"] = cited
            self.assertTrue(self.score()["passed"])
        self.response["source_ids"] = ["unit-1", "unit-1"]
        self.assertFalse(self.score()["passed"])

    def test_wrong_status_and_malformed_reader_response(self):
        self.response["status"] = "conflict"
        self.assertFalse(self.score()["status_ok"])
        for response in (None, {}, [], dict(self.response, extra=True), dict(self.response, source_ids=[{}])):
            with self.subTest(response=response):
                self.assertFalse(grade(self.episode, self.question, response, self.evidence)["passed"])
        self.response["status"] = "answer"
        for evidence in (None, {}, [None], [dict(self.evidence[-1], source=None)]):
            self.assertFalse(grade(self.episode, self.question, self.response, evidence)["passed"])


class FrozenCorpora(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.manifest = self.root / "pilot.json"
        self.rows = {
            split: [example(f"{split}-{i}", f"{split}-project-{i}") for i in range(count)]
            for split, count in SPLIT_COUNTS.items()
        }

    def freeze(self):
        specs = {}
        for split, rows in self.rows.items():
            raw = "".join(json.dumps(r, ensure_ascii=False) + "\n" for r in rows).encode()
            path = self.root / (split + ".ndjson")
            path.write_bytes(raw)
            specs[split] = {"path": path.name, "sha256": hashlib.sha256(raw).hexdigest()}
        self.manifest.write_text(json.dumps({"corpora": specs}), encoding="utf-8")

    def test_frozen_bytes_and_counts(self):
        self.freeze()
        self.assertEqual(self.rows, load_corpora(self.manifest))
        with (self.root / "sealed.ndjson").open("ab") as stream:
            stream.write(b" ")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            load_corpora(self.manifest)
        self.rows["dev"].pop()
        self.freeze()
        with self.assertRaisesRegex(ValueError, "expected 12 histories"):
            load_corpora(self.manifest)

    def test_duplicate_episode_and_cross_split_distractor(self):
        self.rows["sealed"][0]["id"] = self.rows["dev"][0]["id"]
        self.freeze()
        with self.assertRaisesRegex(ValueError, "duplicate episode"):
            load_corpora(self.manifest)
        self.rows["sealed"][0]["id"] = "sealed-distinct"
        self.rows["sealed"][0]["sessions"][1]["scope"] = self.rows["seed"][1]["scope"]
        self.freeze()
        with self.assertRaisesRegex(ValueError, "project appears"):
            load_corpora(self.manifest)

    def test_invalid_gold_rejected(self):
        ep = example()
        for bad in (
            {"mode": "unknown"},
            {"mode": "conflict", "answer": None, "aliases": []},
            {"aliases": "wrong"},
            {"evidence_sets": [["missing"]]},
            {"evidence_sets": [["unit-1"]]},
            {"evidence_sets": [[]]},
            {"view": {}},
            {"query": None},
        ):
            with self.subTest(bad=bad):
                candidate = copy.deepcopy(ep)
                candidate["questions"][0].update(bad)
                with self.assertRaises(ValueError):
                    validate_episode(candidate)


if __name__ == "__main__":
    unittest.main()
