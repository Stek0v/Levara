import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock

from benchmark import public_reader_scores as s


def case(group="multihop", ds="longmemeval"):
    src = [{"key": "R1", "value": "2018\nuser: message"}]
    return {"dataset": ds, "qid": "q" + group, "question": "When?", "question_date": "", "group": group,
            "answers": [] if group == "abstention" else ["Café Central"],
            "oracle": src, "retrieved": src, "oracle_flags": []}


def reply(status="answer", text="Cafe\u0301  Central"):
    return {"status": status, "answer": text if status == "answer" else None,
            "source_keys": ["R1"] if status == "answer" else [], "quotes": {}}


class PublicQAScoringTests(unittest.TestCase):
    def test_offline_exact_and_abstention_do_not_credit_guesses(self):
        for status, answer, group, expected in [
                ("answer", "Cafe\u0301  CENTRAL", "multihop", 1),
                ("answer", "Café", "multihop", 0), ("answer", "Café Central", "abstention", 0),
                ("unknown", "", "abstention", 1), ("unknown", "", "temporal", 0)]:
            row = {"reply": reply(status, answer), "valid": True, "context_sha256": "x"}
            scored = s.score_arm(case(group), row, False, None)
            self.assertEqual(scored["scores"]["strict_value_status"], expected)
        invalid = {"valid": False, "reply": None, "context_sha256": "x"}
        self.assertEqual(s.score_arm(case("abstention"), invalid, False, None)["scores"]["strict_value_status"], 0)

    def test_reference_f1_components_and_temporal_differences(self):
        try:
            s.stemmer()
        except ModuleNotFoundError:
            self.skipTest("Porter F1 requires nltk")
        self.assertEqual(s.locomo_f1("multihop", "dogs", "a dog, the cat"), .5)
        self.assertEqual(s.locomo_f1("multihop", "cat, dogs, frog", "the dogs, the cat"), 1)
        self.assertEqual(s.locomo_f1("temporal", "the 18th day", "the day"), 2/3)
        self.assertEqual(s.locomo_f1("temporal", "5", "15"), 0)
        row = {"valid": True, "reply": reply(text="Lyon; Pisa"), "context_sha256": "x"}
        scored = s.score_arm({**case(ds="locomo"), "answers": ["Lyon, Pisa"]}, row, True, None)["scores"]
        self.assertLess(scored["locomo_f1"], scored["list_delimiter_f1"])
        self.assertEqual(scored["list_delimiter_f1"], 1)

    def test_run_requires_exact_pair_identity_raw_reply_and_packets(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            c = case()
            (root / "cases.json").write_text(json.dumps([c]))
            (root / "manifest.json").write_text(json.dumps({"questions": 1, "cases_sha256": s.fingerprint([c])}))
            for arm in s.ARMS:
                row = {"identity": {"dataset": c["dataset"], "qid": c["qid"], "arm": arm},
                       "context_sha256": s.fingerprint(s.packet(c, arm)), "reply": reply(), "stop": "stop",
                       "raw": json.dumps(reply()), "valid": True}
                (root / f"0000-{arm}.json").write_text(json.dumps(row))
            s.load_run(root)
            with self.assertRaisesRegex(ValueError, "raw and parsed"):
                (root / "0000-retrieved.json").write_text(json.dumps({**row, "raw": "null"}))
                s.load_run(root)
            with self.assertRaisesRegex(ValueError, "identity or context differs"):
                (root / "0000-retrieved.json").write_text(json.dumps({**row, "context_sha256": "wrong"}))
                s.load_run(root)
            (root / "0000-retrieved.json").unlink()
            with self.assertRaisesRegex(ValueError, "incomplete"):
                s.load_run(root)

    def test_judge_blinding_cache_identity_and_validated_verdict(self):
        http = Mock()
        http.post.return_value.json.return_value = {"done": True, "done_reason": "stop", "prompt_eval_count": 60,
                                                     "message": {"content": '{"correct":true}'}}
        spec = ["llama", "temporal", "When?", "August", "August"]
        payload = s.judge_request(*spec)
        self.assertEqual(set(json.loads(payload["messages"][1]["content"])), {"question", "reference", "response"})
        self.assertIn(s.JUDGE_TIME, payload["messages"][0]["content"])
        with tempfile.TemporaryDirectory() as temp:
            cache = Path(temp)
            first = s.judge_one(http, "http://localhost", cache, "digest", *spec)
            self.assertEqual(first, s.judge_one(http, "http://localhost", cache, "digest", *spec))
            http.post.assert_called_once()
            _, other = s.judge_one(http, "http://localhost", cache, "digest2", *spec)
            self.assertNotEqual(other, first[1])
            path = cache / (other + ".json")
            path.write_text(json.dumps({"input_sha256": other, "raw": '{"correct":false}', "correct": True}))
            with self.assertRaisesRegex(ValueError, "cache mismatch"):
                s.judge_one(http, "http://localhost", cache, "digest2", *spec)
        with self.assertRaises(ValueError):
            s.verdict('{"correct":1}')


if __name__ == "__main__":
    unittest.main()
