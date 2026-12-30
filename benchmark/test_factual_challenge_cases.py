import hashlib
import json
import unittest
from collections import Counter
from datetime import datetime, timedelta
from pathlib import Path

from benchmark.factual_answer_quality import grade
from benchmark.factual_quality import load_fixture


FIXTURE = Path(__file__).with_name("factual_challenge_cases.json")


class FactualChallengeTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.fixture = load_fixture(FIXTURE)
        cls.facts = {f["key"]: f for f in cls.fixture["facts"]}
        cls.cases = {c["id"]: c for c in cls.fixture["cases"]}

    def test_frozen_cohorts_are_disjoint_and_cover_the_challenge(self):
        self.assertEqual(hashlib.sha256(FIXTURE.read_bytes()).hexdigest(),
                         "4edf76209f49741d8b686f3fd7fad2f57dd01eac63d49cbcb1cd084c68e75488")
        original = json.loads(FIXTURE.with_name("factual_quality_cases.json").read_text())
        self.assertTrue(self.cases.keys().isdisjoint(c["id"] for c in original["cases"]))
        self.assertTrue(self.facts.keys().isdisjoint(f["key"] for f in original["facts"]))
        projects = {p["id"] for p in self.fixture["projects"]}
        self.assertEqual(projects, {"zaton", "prizma", "sandal", "veresk"})
        self.assertEqual(Counter(c["project"] for c in self.cases.values()),
                         {project: 13 for project in projects})
        self.assertEqual(Counter(c["difficulty"] for c in self.cases.values()),
                         {"easy": 9, "medium": 16, "hard": 27})
        self.assertEqual(Counter(c["answer_mode"] for c in self.cases.values()),
                         {"answer": 40, "unknown": 8, "conflict": 4})
        questions = {c["query"] for c in self.cases.values()}
        self.assertEqual(len(questions), 52)
        self.assertTrue(questions.isdisjoint(c["query"] for c in original["cases"]))
        self.assertEqual(len(self.facts), 57)
        self.assertEqual({f["project"] for f in self.facts.values()}, projects)

    def test_project_and_filter_constrained_evidence(self):
        for case in self.cases.values():
            with self.subTest(case=case["id"]):
                visible = {
                    key: dict(f, id="row-" + key, collection=f["project"], owner_id="fixture-owner")
                    for key, f in self.facts.items()
                    if f["project"] == case["project"]
                    and all(f[field] == case[field] for field in ("room", "hall") if field in case)
                }
                keys = case["expected_keys"]
                self.assertTrue(set(keys) <= visible.keys())
                self.assertLessEqual(len(keys), 5)
                self.assertEqual(len(keys) == 0, case["answer_mode"] == "unknown")
                if case["answer_mode"] == "conflict":
                    self.assertEqual(len(keys), 2)
                    self.assertNotEqual(visible[keys[0]]["value"], visible[keys[1]]["value"])
                # Exercise exactly the response shape accepted by the strict grader.
                reference = {
                    "status": case["answer_mode"],
                    "answer": case["expected_answers"][0] if case["answer_mode"] == "answer" else None,
                    "source_keys": keys,
                    "quotes": {k: visible[k]["value"] for k in keys},
                }
                context = [visible[k] for k in keys]
                self.assertTrue(grade(case, reference, context, visible)["pass"])
                if keys:
                    self.assertFalse(grade(case, reference, context[1:], visible)["pass"])
                else:
                    # A canonical distractor quoted in an unsupported answer still fails.
                    wrong = next(iter(visible.values()))
                    guess = dict(status="answer", answer=wrong["value"], source_keys=[wrong["key"]],
                                 quotes={wrong["key"]: wrong["value"]})
                    self.assertFalse(grade(case, guess, [wrong], visible)["pass"])

    def test_derived_quantities_and_boundaries(self):
        # Label arithmetic independently of lexical matching or the reader.
        shift = datetime(2026, 10, 5, 23, 50) + timedelta(minutes=25)
        arrival = datetime(2026, 9, 16, 9, 45) + timedelta(minutes=35)
        expected = {
            "q105": arrival.strftime("%H:%M"), "q106": 4 * 18, "q107": 4 * 18 - 52,
            "q113": 45 - 10, "q116": 51 - 48, "q117": "да" if 42 <= 47 <= 48 else "нет",
            "q118": 51 - 47, "q121": 750 + 1250, "q126": 1250 - 750,
            "q129": 7 * 35, "q130": 7 * 35 - 230, "q131": 230 // 35,
            "q138": shift.strftime("%d.%m.%Y %H:%M"), "q142": 18 + 12, "q143": 18 - 11,
        }
        for case_id, value in expected.items():
            with self.subTest(case=case_id):
                self.assertEqual(self.cases[case_id]["expected_answers"][0], str(value))
        # Two chronologically distinct sources per old/new answer; both entries stay active.
        for earlier, later in (("q103", "q104"), ("q119", "q120"), ("q144", "q145")):
            self.assertTrue(set(self.cases[earlier]["expected_keys"]).isdisjoint(self.cases[later]["expected_keys"]))
            self.assertTrue(set(self.cases[earlier]["expected_answers"]).isdisjoint(self.cases[later]["expected_answers"]))


if __name__ == "__main__":
    unittest.main()
