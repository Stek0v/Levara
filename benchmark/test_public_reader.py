import json
import unittest
from unittest.mock import Mock

from benchmark import public_reader as reader
from benchmark.public_reader_replay import check_candidate, compare


class PublicReaderTests(unittest.TestCase):
    def test_replay_freezes_question_oracle_and_per_question_token_cap(self):
        base = dict(dataset="locomo", qid="q1", question="Which date?", oracle=["frozen"],
                    retrieved=[{"key": "R1", "value": "a"}], retrieved_ids=["a"], retrieved_refs=["s"])
        case = {**base, "retrieved": [{"key": "R1", "value": "b"}], "retrieved_ids": ["b"]}
        audit = dict(dataset="locomo", qid="q1", baseline_ids=["a"], candidate_ids=["b"],
                     baseline_tokens=30, candidate_tokens=30)
        check_candidate(base, case, audit, {"tokens_in": 30})
        for changed, row in (({**case, "oracle": []}, audit), (case, {**audit, "candidate_tokens": 31}),
                             (case, {**audit, "qid": "another"})):
            with self.assertRaises(ValueError):
                check_candidate(base, changed, row, {"tokens_in": 30})

    def test_retrieval_comparison_uses_previous_sql_as_reference(self):
        def arm(value):
            return {"scores": {"strict_value_status": value}, "valid": True, "status": "answer"}
        row = dict(dataset="locomo", qid="q1", group="temporal", oracle=arm(1), retrieved=arm(0))
        old = dict(judge=None, scorer_sha256="1", nltk_version="2", manifest={"cases_sha256": "base"}, rows=[row])
        new = {**old, "manifest": {"baseline_cases_sha256": "base"}, "rows": [{**row, "retrieved": arm(1)}]}
        result = compare(old, new)["summary"]["locomo/temporal"]["metrics"]["strict_value_status"]
        self.assertEqual((result["retrieved_won"], result["retrieved_lost"]), (1, 0))
        with self.assertRaises(ValueError):
            compare(old, {**new, "rows": [{**row, "oracle": arm(0)}]})

    def test_identical_inputs_send_identical_requests_and_no_grading_metadata(self):
        sources = [{"key": "R1", "value": "user: The ferry docks at dawn."}]
        case = {"oracle": sources, "retrieved": sources, "question": "When?", "question_date": "2024-02-01",
                "answers": ["DO NOT SEND"], "group": "temporal", "oracle_ids": ["secret_label"]}
        body = reader.packet(case, "oracle")
        self.assertEqual(body, reader.packet(case, "retrieved"))
        self.assertEqual(set(body), {"question", "question_date", "records"})
        reply = {"status": "answer", "answer": "dawn", "source_keys": ["R1"], "quotes": {}}
        session = Mock()
        response = {"done": True, "done_reason": "stop", "prompt_eval_count": 60, "eval_count": 10,
                    "message": {"content": json.dumps(reply)}}
        session.post.return_value.json.return_value = response
        self.assertTrue(reader.generate(session, "http://127.0.0.1", "model", body)["valid"])
        request = session.post.call_args.kwargs["json"]
        self.assertEqual(json.loads(request["messages"][1]["content"]), body)
        self.assertNotIn("DO NOT SEND", str(request))
        self.assertNotIn("secret_label", str(request))
        response["done_reason"] = "length"
        self.assertFalse(reader.generate(session, "http://127.0.0.1", "model", body)["valid"])

    def test_oracle_beyond_five_and_scope_checks(self):
        keys = [f"R{i}" for i in range(8)]
        options = reader.schema(keys)["oneOf"][0]["properties"]["source_keys"]
        self.assertEqual(options["items"]["enum"], keys)
        answer = dict(status="answer", answer="both", source_keys=keys, quotes={})
        self.assertTrue(reader.selection_valid(answer, keys))
        for sources in (["R0", "R0"], ["R8"], []):
            self.assertFalse(reader.selection_valid({**answer, "source_keys": sources}, keys))
        self.assertFalse(reader.selection_valid({**answer, "status": "unknown"}, keys))
        self.assertTrue(reader.selection_valid(dict(status="unknown", answer=None, source_keys=[], quotes={}), []))
