import copy
import json
import unittest
from unittest.mock import Mock

import requests

from benchmark import public_premise_check as check
from benchmark.public_reader import fingerprint, serialized


def response(content, **override):
    result = Mock()
    result.json.return_value = {
        "message": {"content": serialized(content)},
        "done_reason": "stop",
        "done": True,
        "prompt_eval_count": 45,
        "eval_count": 7,
        **override,
    }
    return result


class PremiseCheckTest(unittest.TestCase):
    def setUp(self):
        self.body = {
            "question": "Which team has the packet for station Q?",
            "question_date": "2027-11-12",
            "records": [
                {"key": "R1", "value": "Station P uses Dune. Station Q uses Quartz."},
                {
                    "key": "R2",
                    "value": "Quartz packets go to Birch. Dune packets go to Elm.",
                },
            ],
        }
        self.draft = {
            "status": "answer",
            "answer": "Birch",
            "source_keys": ["R1", "R2"],
            "quotes": {},
        }
        self.row = dict(
            valid=True,
            stop="stop",
            reply=self.draft,
            raw=serialized(self.draft),
            context_sha256=fingerprint(self.body),
        )
        self.session = Mock()

    def verify(self, *replies):
        self.session.post.side_effect = replies
        result = check.verify(
            self.session, "http://localhost", "reviewer", self.body, self.row
        )
        trace = result["trace"]
        if self.row["valid"] and self.row["reply"]["status"] != "unknown":
            self.assertEqual(
                (trace["outcome"], trace["quotes"]),
                check.replay_trace(self.body, self.draft, trace),
            )
        return result

    def accepted_trace(self):
        return self.verify(
            response({"choice": 2}),
            response({"choice": 1}),
            response(
                {
                    "relation": "Q uses Quartz and Birch handles Quartz.",
                    "verdict": "supported",
                }
            ),
        )

    def test_selects_each_premise_in_its_own_record(self):
        result = self.accepted_trace()
        self.assertEqual(self.draft, result["reply"])
        self.assertEqual(
            result["trace"]["quotes"],
            [
                {"key": "R1", "number": 2, "text": "Station Q uses Quartz."},
                {"key": "R2", "number": 1, "text": "Quartz packets go to Birch."},
            ],
        )
        requests_sent = [c.kwargs["json"] for c in self.session.post.call_args_list]
        inputs = [json.loads(r["messages"][1]["content"]) for r in requests_sent]
        expected = [
            [[1, "Station P uses Dune."], [2, "Station Q uses Quartz."]],
            [[1, "Quartz packets go to Birch."], [2, "Dune packets go to Elm."]],
        ]
        for i, excerpts in enumerate(expected):
            self.assertEqual(inputs[i]["excerpts"], excerpts)
            self.assertEqual(
                requests_sent[i]["format"]["properties"],
                {"choice": {"type": "integer", "enum": [0, 1, 2]}},
            )
        self.assertEqual(result["trace"]["quotes"], inputs[-1]["premises"])

    def test_declined_relation_and_missing_premise_are_refusals(self):
        for choice, issue in ((1, "participant"), (0, "missing_link")):
            with self.subTest(issue=issue):
                result = self.verify(
                    response({"choice": 2}),
                    response({"choice": choice}),
                    response(
                        {
                            "verdict": issue,
                            "relation": "Packet ownership is not established.",
                        }
                    ),
                )
                self.assertEqual(result["trace"]["outcome"], "unsupported")
                self.assertEqual(result["reply"], check.UNKNOWN)
                self.assertTrue(result["valid"])
        result = self.verify(
            response({"choice": 2}),
            response({"choice": 0}),
            response({"verdict": "supported", "relation": "Q uses Quartz."}),
        )
        self.assertEqual(result["trace"]["outcome"], "technical_error")
        self.assertFalse(result["valid"])

    def test_failed_calls_and_invalid_selections_do_not_become_refusals(self):
        for bad in (
            response({"choice": True}),
            response({"choice": [1]}),
            response({"choice": 3}),
            response({"choice": 1}, done_reason="length"),
            response({"choice": 1}, prompt_eval_count=check.reader.OPTIONS["num_ctx"]),
            response(None, message={"content": '{"choice":1,"choice":2}'}),
            response(None, message={"content": None}),
            response({"choice": 1}, eval_count=None),
            requests.Timeout(),
            requests.Timeout("deadline"),
        ):
            with self.subTest(bad=bad):
                result = self.verify(response({"choice": 2}), bad)
                self.assertEqual(result["trace"]["outcome"], "technical_error")
                self.assertFalse(result["valid"])
                self.assertIsNone(result["reply"])
                self.assertEqual(len(result["trace"]["steps"]), 2)
                self.assertEqual(len(result["trace"]["quotes"]), 1)

    def test_replay_rejects_replaced_request_or_missing_steps(self):
        trace = self.accepted_trace()["trace"]
        for key in ("model", "request", "extra_step", "decision", "missing_step"):
            with self.subTest(key=key):
                edited = copy.deepcopy(trace)
                if key == "model":
                    edited["model"] = "other"
                elif key == "request":
                    edited["steps"][0]["request_sha256"] = edited["steps"][1][
                        "request_sha256"
                    ]
                elif key == "extra_step":
                    edited["steps"].append(edited["steps"][-1])
                elif key == "decision":
                    edited["decision"]["relation"] = "Different claim."
                else:
                    edited["steps"].pop()
                with self.assertRaises(RuntimeError):
                    check.replay_trace(self.body, self.draft, edited)

    def test_abstention_and_invalid_draft_cost_no_calls(self):
        for valid, draft, expected in (
            (True, check.UNKNOWN, "unchanged_unknown"),
            (False, None, "unchanged_invalid"),
        ):
            self.row.update(valid=valid, reply=draft, raw=serialized(draft))
            result = self.verify()
            self.assertEqual(
                (result["valid"], result["reply"], result["trace"]["outcome"]),
                (valid, draft, expected),
            )
        self.session.post.assert_not_called()
