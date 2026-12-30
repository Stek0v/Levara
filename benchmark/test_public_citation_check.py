import json
import unittest
from unittest.mock import Mock, patch

import requests

from benchmark import public_citation_check as check
from benchmark import public_reader as reader


class CitationCheckTest(unittest.TestCase):
    def setUp(self):
        self.body = {"question": "Which team did I coach in June?", "question_date": "2027-07-01",
                     "records": [{"key": "R1", "value": "May 12 Ada: Blue.\nJune 2 Ada: I coach Red."},
                                 {"key": "R2", "value": "June 3 Kai: I captain Green."}]}
        self.reply = {"status": "answer", "answer": "Red", "source_keys": ["R1"], "quotes": {}}
        self.row = {"reply": self.reply, "valid": True, "raw": json.dumps(self.reply), "stop": "stop",
                    "context_sha256": reader.fingerprint(self.body)}
        self.verdict = {"excerpts": {"R1": [2]}, "participant": True, "property": True, "date": True}
        self.session = Mock()

    def verify(self, verdict):
        self.session.post.return_value.json.return_value = {
            "message": {"content": json.dumps(verdict)}, "done": True, "done_reason": "stop",
            "prompt_eval_count": 101, "eval_count": 26}
        return check.verify(self.session, "http://localhost:18629", "test", self.body, self.row)

    def test_selected_excerpt_and_all_dimensions_required(self):
        row = self.verify(self.verdict)
        self.assertEqual(self.reply, row["reply"])
        self.assertEqual([{"key": "R1", "number": 2, "text": "June 2 Ada: I coach Red."}],
                         row["trace"]["quotes"])
        request = self.session.post.call_args.kwargs["json"]
        sent = json.loads(request["messages"][1]["content"])
        self.assertEqual(self.body["records"][1], sent["records"][1])
        self.assertEqual(self.body["question_date"], sent["question_date"])
        for change in ({"participant": False}, {"property": False}, {"date": False},
                       {"excerpts": {"R1": []}}):
            row = self.verify({**self.verdict, **change})
            self.assertTrue(row["valid"])
            self.assertEqual(check.UNKNOWN, row["reply"])
            self.assertEqual("unsupported", row["trace"]["outcome"])

    def test_conflict_requires_evidence_from_each_frozen_source(self):
        conflict = {"status": "conflict", "answer": None, "source_keys": ["R1", "R2"], "quotes": {}}
        self.row.update(reply=conflict, raw=json.dumps(conflict))
        row = self.verify({**self.verdict, "excerpts": {"R1": [2], "R2": []}})
        self.assertEqual(check.UNKNOWN, row["reply"])
        row = self.verify({**self.verdict, "excerpts": {"R1": [1], "R2": [1]}})
        self.assertEqual(conflict, row["reply"])
        self.assertEqual([self.body["records"][1]["value"]],
                         [q["text"] for q in row["trace"]["quotes"] if q["key"] == "R2"])

    def test_invalid_review_cannot_be_a_semantic_refusal(self):
        for change in ({"excerpts": {"R2": [1]}}, {"excerpts": {"R1": [True]}},
                       {"excerpts": {"R1": [3]}}, {"excerpts": {"R1": [1, 1]}},
                       {"date": 1}, {"extra": True}):
            row = self.verify({**self.verdict, **change})
            self.assertFalse(row["valid"])
            self.assertEqual("technical_error", row["trace"]["outcome"])
        for change in ({"done_reason": "length"}, {"prompt_eval_count": check.OPTIONS["num_ctx"]},
                       {"message": {"content": '{"participant": true, "participant": false}'}}):
            self.session.post.return_value.json.return_value.update(change)
            row = check.verify(self.session, "http://localhost", "test", self.body, self.row)
            self.assertFalse(row["valid"])
            self.session.post.return_value.json.return_value.update(
                done_reason="stop", prompt_eval_count=101)
        self.session.post.side_effect = requests.Timeout()
        self.assertIsNone(check.verify(self.session, "http://localhost", "test", self.body, self.row)["reply"])

    def test_no_new_sources_or_review_of_unavailable_drafts(self):
        with self.assertRaisesRegex(ValueError, "context differs"):
            check.verify(self.session, "http://localhost", "test", {**self.body, "question": "other"}, self.row)
        for valid, draft in [(True, check.UNKNOWN), (False, None)]:
            row = {**self.row, "reply": draft, "raw": json.dumps(draft), "valid": valid}
            out = check.verify(self.session, "http://localhost", "test", self.body, row)
            self.assertEqual(draft, out["reply"])
            self.assertEqual(valid, out["valid"])
        self.session.post.assert_not_called()

    def test_live_reader_sends_only_allowed_packet_to_each_stage(self):
        hidden = {**self.body, "gold": "DO NOT TRANSMIT",
                  "records": [{**r, "private_id": "DO NOT TRANSMIT"} for r in self.body["records"]]}
        self.verify(self.verdict)
        with patch.object(reader, "generate", return_value=self.row) as generate:
            row = check.generate_verified(self.session, "http://localhost", "base", "test", hidden)
        self.assertEqual(self.body, generate.call_args.args[-1])
        self.assertNotIn("DO NOT TRANSMIT", str(self.session.post.call_args))
        self.assertEqual("accepted", row["trace"]["outcome"])
