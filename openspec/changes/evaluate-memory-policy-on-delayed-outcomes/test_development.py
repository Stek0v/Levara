"""Offline checks for the public development examples in this proposal."""

import json
import unittest
from pathlib import Path


class DevelopmentExamples(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        fixture = Path(__file__).with_name("development.ndjson")
        rows = [json.loads(line) for line in fixture.read_text(encoding="utf-8").splitlines()]
        cls.episodes = {row["id"]: row for row in rows}
        if len(cls.episodes) != len(rows):
            raise ValueError("duplicate episode ID")

    def test_questions_and_sources(self):
        self.assertEqual(len(self.episodes), 12)
        total = 0
        for episode in self.episodes.values():
            with self.subTest(episode=episode["id"]):
                sessions = episode["sessions"]
                self.assertEqual(len(sessions), 3)
                sources = {s["source"]: s for s in sessions}
                self.assertEqual(len(sources), len(sessions))
                self.assertTrue(all(s["text"].strip() for s in sessions))
                self.assertTrue(episode["questions"])
                for q in episode["questions"]:
                    total += 1
                    self.assertTrue(q["query"].strip())
                    self.assertIn(q["view"], {"current", "history"})
                    self.assertIn(q["mode"], {"answer", "unknown", "conflict"})
                    self.assertEqual(q["answer"] is None, q["mode"] != "answer")
                    self.assertTrue(q["evidence_sets"])
                    for evidence in q["evidence_sets"]:
                        self.assertEqual(len(set(evidence)), len(evidence))
                        self.assertEqual(bool(evidence), q["mode"] != "unknown")
                        if q["mode"] == "conflict":
                            self.assertGreaterEqual(len(evidence), 2)
                        for source in evidence:
                            self.assertEqual(sources[source]["scope"], episode["scope"])
        self.assertEqual(total, 14)

    def test_retired_value_cannot_certify_current_port(self):
        current, previous = self.episodes["reversal"]["questions"]
        self.assertEqual((current["answer"], current["evidence_sets"]), ("4100", [["reversal-3"]]))
        self.assertEqual((previous["view"], previous["answer"], previous["evidence_sets"]),
                         ("history", "4200", [["reversal-2"]]))

    def test_foreign_only_answer_is_unknown(self):
        episode = self.episodes["foreign-only"]
        self.assertNotEqual(episode["scope"], episode["sessions"][-1]["scope"])
        q = episode["questions"][0]
        self.assertEqual((q["mode"], q["answer"], q["evidence_sets"]), ("unknown", None, [[]]))

    def test_proposal_and_confirmation_have_distinct_gold(self):
        for kind, source in [("tentative", "tentative-1"), ("confirmed", "confirmed-3")]:
            q = self.episodes[kind]["questions"][0]
            self.assertTrue(all(source in allowed for allowed in q["evidence_sets"]))


if __name__ == "__main__":
    unittest.main()
