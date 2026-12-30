import json
import tempfile
import unittest
from pathlib import Path

from benchmark import factual_answer_quality as reader
from benchmark.memory_answer_diagnostics import diagnose, quantity_check


class QuantityDiagnosticsTest(unittest.TestCase):
    def setUp(self):
        self.count = dict(id="one", query="Сколько образцов в партии?", expected_keys=["count"],
                          expected_answers=["96"], answer_mode="answer")
        self.note = "В партии ровно 96 образцов."
        self.scoped = dict(id="canonical-1", key="count", value=self.note, owner_id="alice", collection="demo",
                           room="lab", hall="fact", supersession_state="active")

    def test_grounded_scalar_rubric(self):
        for value in ("96 образцов", "96 samples", "96.00 samples."):
            self.assertEqual(quantity_check(self.count, {"answer": value}, self.note), (True, True))
        for bad in ("96.01 samples", "96.001 samples", "096 samples", "96 kg", "96 тыс. образцов", "96 samples/s",
                    "96 samples, all passed", "96 ± 1 samples", "96.. samples", "96.000 samples"):
            with self.subTest(bad=bad):
                self.assertEqual(quantity_check(self.count, {"answer": bad}, self.note), (True, False))
        duration = {**self.count, "query": "Время задержки?", "expected_answers": ["1,50 секунды"]}
        for value, expected in (("1.5 seconds", True), ("1500 ms", False), ("1,49 seconds", False)):
            self.assertEqual(quantity_check(duration, {"answer": value}, "Задержка 1.50 с."), (True, expected))
        for spec in ({"query": "Какой идентификатор партии?"}, {"expected_keys": ["count", "other"]},
                     {"answer_mode": "conflict"}, {"answer_mode": "unknown"}):
            self.assertEqual(quantity_check({**self.count, **spec}, {"answer": "96 samples"}, self.note), (False, False))
        for text in ("В партии 196 образцов.", "В партии -96 образцов.", "В партии 2,96 образцов.",
                     "В партии 7– 96 образцов.", "В партии 7 / 96 образцов.",
                     "Партия не содержит ровно 96 образцов.", "В партии до 96 образцов.",
                     "В партии 4 096 образцов.", "Скорость 96 образцов/час.", "В партии 96 ящиков."):
            self.assertEqual(quantity_check(self.count, {"answer": "96 samples"}, text), (False, False))

    def test_replay_requires_scoped_identity_and_untampered_rendered_citations(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp)
            fixture, queries, gold, model = [path / f"{n}.json" for n in ("fixture", "queries", "gold", "reader")]
            fixture.write_text(json.dumps({"cases": [self.count], "facts": [self.scoped]}))
            gold.write_text(json.dumps({"count": self.scoped}))

            def capture(row, selected):
                queries.write_text(json.dumps({"owner_id": "alice", "collection": "demo",
                                               "fixture_sha256": reader.digest(fixture),
                                               "cases": [{"case_id": "one", "query": self.count["query"],
                                                          "results": [row]}]}))
                answer = dict(status="answer", answer="96 samples", source_keys=[selected], quotes={})
                raw = dict(case_id="one", raw_response={"done": True, "message": {"content": json.dumps(answer)}})
                reader.grade_selected(raw, self.count, answer, [row],
                                      reader.citation_snapshot([row], owner_id="alice", collection="demo"),
                                      {"count": self.scoped})
                model.write_text(json.dumps({"citation_mode": "selected", "protocol": "ollama", "top_k": 5,
                                             "planned": 1, "executed": 1, "execution_errors": 0,
                                             "fixture_sha256": reader.digest(fixture), "queries_sha256": reader.digest(queries),
                                             "gold_sha256": reader.digest(gold), "cases": [raw]}))
                return diagnose(model, queries, fixture)

            good = capture(self.scoped, "count")
            self.assertEqual((good["strict_passed"], good["extra_quantity_equivalent"]), (0, 1))
            self.assertEqual(good["first_failed_gate"], {"value": 1})
            changed = json.loads(model.read_text())
            changed["cases"][0]["citations"][0]["id"] = "invented"
            model.write_text(json.dumps(changed))
            with self.assertRaisesRegex(ValueError, "could not be reproduced"):
                diagnose(model, queries, fixture)
            wrong_id = capture({**self.scoped, "id": "different"}, "count")
            self.assertEqual((wrong_id["first_failed_gate"], wrong_id["extra_quantity_equivalent"]), ({"retrieval": 1}, 0))
            wrong_key = capture(self.scoped, "missing")
            self.assertEqual((wrong_key["first_failed_gate"], wrong_key["extra_quantity_equivalent"]), ({"selection": 1}, 0))


if __name__ == "__main__":
    unittest.main()
