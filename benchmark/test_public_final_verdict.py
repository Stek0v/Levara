import copy
import json
import unittest
from unittest.mock import Mock

import requests

from benchmark import public_final_verdict as check
from benchmark.test_public_premise_check import response


class FinalVerdictTest(unittest.TestCase):
    def setUp(self):
        self.body = {
            "question": "What is the full length?",
            "question_date": "2023-06-02",
            "expected_answer": "GOLD SENTINEL",
            "records": [
                {
                    "key": "R1",
                    "value": "2023/06/01 (Thu) 11:20\nBo: Six sections are two cm each. An unrelated fact.",
                },
                {"key": "R2", "value": "The background record."},
            ],
        }
        self.draft = {
            "status": "answer",
            "source_keys": ["R1"],
            "answer": "12 cm.",
            "quotes": {},
        }
        self.row = dict(
            valid=True,
            stop="stop",
            raw=check.reader.serialized(self.draft),
            reply=self.draft,
        )
        self.session = Mock()

    def run_verifier(self, *server_responses, frozen=None):
        self.session.post.reset_mock()
        self.session.post.side_effect = server_responses
        result = check.verify(
            self.session,
            "http://localhost",
            "reviewer",
            self.body,
            self.row,
            frozen=frozen,
        )
        trace = result["trace"]
        self.assertEqual(
            (trace["outcome"], trace["quotes"]),
            check.replay_trace(self.body, self.draft, trace),
        )
        return result

    def test_live_selection_keeps_draft_and_gold_out_of_reconstruction(self):
        result = self.run_verifier(
            response({"choice": 2}),
            response({"status": "answer", "answer": "12 CM"}),
            response({"applicable": "yes"}),
        )
        self.assertEqual(result["reply"], self.draft)
        payloads = [
            json.loads(c.kwargs["json"]["messages"][1]["content"])
            for c in self.session.post.call_args_list
        ]
        self.assertEqual(3, len(payloads))
        self.assertEqual(
            payloads[1],
            dict(
                question=self.body["question"],
                question_date=self.body["question_date"],
                premises=[
                    dict(
                        quote="Bo: Six sections are two cm each.",
                        speaker="Bo",
                        record_date="2023/06/01 (Thu) 11:20",
                    )
                ],
            ),
        )
        self.assertEqual(payloads[2]["answer"], self.draft["answer"])

    def test_only_timestamp_headers_can_add_record_date(self):
        quote = "Bob: I like tea."
        for header, keep in (
            ("2025-12-01", True),
            ("2:16 pm on 6 May, 2023", True),
            ("2025-12-01 Alice: The code is red.", False),
            ("2:16 pm on 6 May, 2023. The code is red.", False),
        ):
            with self.subTest(header=header):
                body = {"records": [{"key": "A", "value": header + "\n" + quote}]}
                spans = check.premise.excerpts(body)["A"]
                selection = {
                    "key": "A",
                    "number": spans.index(quote) + 1,
                    "text": quote,
                }
                items = check.evidence(body, [selection])
                expected = {"quote": quote, "speaker": "Bob"}
                if keep:
                    expected["record_date"] = header
                self.assertEqual(items, [expected])

    def test_normalization_and_veto(self):
        self.assertEqual(
            check.canonical("  CINQ  cafe\u0301s.  "), check.canonical("cinq cafés")
        )
        for left, right in (
            ("-12", "12"),
            ("1.2", "12"),
            ("12 cm", "12 m"),
            ("June 1", "1 June"),
            ("Anne", "Annie"),
        ):
            self.assertNotEqual(check.canonical(left), check.canonical(right))
        for answer, reason, confirm in (
            ("12 m", "reconstructed_text_differs", []),
            ("12 cm", "applicability_rejected", [response({"applicable": "no"})]),
        ):
            with self.subTest(reason=reason):
                result = self.run_verifier(
                    response({"choice": 2}),
                    response({"status": "answer", "answer": answer}),
                    *confirm,
                )
                self.assertEqual(
                    (result["reply"]["status"], result["trace"]["decision"]["reason"]),
                    ("unknown", reason),
                )
                self.assertEqual(len(result["trace"]["steps"]), 2 + len(confirm))

    def test_missing_premise_or_unavailable_proof(self):
        result = self.run_verifier(response({"choice": 0}))
        self.assertEqual(
            result["trace"]["decision"]["reason"], "missing_selected_premise"
        )
        self.assertEqual(self.session.post.call_count, 1)
        result = self.run_verifier(
            response({"choice": 2}),
            response({"status": "unknown", "answer": "unknown"}),
        )
        self.assertEqual(
            result["trace"]["decision"]["reason"], "reconstructed_status_differs"
        )
        self.assertEqual(self.session.post.call_count, 2)
        self.draft["source_keys"] = ["OUTSIDE_PACKET"]
        self.row["raw"] = check.reader.serialized(self.draft)
        with self.assertRaises(ValueError):
            self.run_verifier()
        self.session.post.assert_not_called()

    def test_technical_failures_remain_invalid(self):
        for failure in (
            requests.Timeout(),
            response({"status": "wrong", "answer": "12 cm"}),
            response({"status": "answer", "answer": "12 cm"}, done_reason="length"),
        ):
            with self.subTest(failure=failure):
                result = self.run_verifier(response({"choice": 2}), failure)
                self.assertFalse(result["valid"])
                self.assertIsNone(result["reply"])
                self.assertEqual(result["trace"]["outcome"], "technical_error")

    def test_reuses_and_rechecks_frozen_selector(self):
        server = Mock()
        server.post.side_effect = [
            response({"choice": 2}),
            response({"relation": "six times two", "verdict": "supported"}),
        ]
        frozen = check.premise.verify(
            server, "http://localhost", "reviewer", self.body, self.row
        )
        result = self.run_verifier(
            response({"status": "answer", "answer": "12 cm"}),
            response({"applicable": "yes"}),
            frozen=frozen,
        )
        trace = result["trace"]
        self.assertEqual(trace["steps"][0], frozen["trace"]["steps"][0])
        self.assertEqual(trace["reused_steps"], 1)
        self.assertEqual(self.session.post.call_count, 2)
        broken = copy.deepcopy(frozen)
        broken["trace"]["steps"][0]["request_sha256"] = "mismatch"
        with self.assertRaises(RuntimeError):
            self.run_verifier(frozen=broken)
        self.session.post.assert_not_called()
        broken = copy.deepcopy(trace)
        broken["steps"][1]["request_sha256"] = "mismatch"
        with self.assertRaises(RuntimeError):
            check.replay_trace(self.body, self.draft, broken)
