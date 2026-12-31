"""Verify stage isolation and fail-closed boundaries without a model."""

import json
import unittest

from . import public_link_check as check
from . import public_premise_check as premise
from . import public_reader as reader


class LinkCheckTest(unittest.TestCase):
    def setUp(self):
        self.body = {
            "question": "Which material did the courier actually use?",
            "records": [
                {
                    "key": "A",
                    "value": "2025-02-01\nInez: I used tin.\nPRIVATE CONTEXT.",
                },
                {"key": "B", "value": "2025-02-02\nCorrection: I used iron."},
            ],
        }
        self.draft = {
            "status": "answer",
            "answer": "the metal tin",
            "source_keys": ["A"],
            "quotes": {},
        }
        self.quotes = [{"key": "A", "number": 2, "text": "Inez: I used tin."}]
        self.yes = dict.fromkeys(check.DIMENSIONS, "yes")

    def decide(self, *outputs):
        self.packets = []
        values = iter(outputs)

        def take(step):
            self.packets.append(step[1])
            return dict(
                done=True,
                finish="stop",
                raw=json.dumps(next(values)),
                tokens_in=1,
                tokens_out=1,
            )

        return check.decide(self.body, self.draft, self.quotes, take)

    def test_isolation_and_counterevidence(self):
        outcome, decision = self.decide(
            {"values": "tin"}, self.yes, {"counterevidence": "yes"}
        )
        self.assertEqual(
            (outcome, decision["reason"]), ("unsupported", "counterevidence")
        )
        extract, link, counter = self.packets
        self.assertNotIn("the metal tin", json.dumps(extract))
        self.assertNotIn("PRIVATE CONTEXT", json.dumps([extract, link]))
        self.assertIn("PRIVATE CONTEXT", json.dumps(counter))
        self.assertEqual(extract["quotations"][0]["speaker"], "Inez")
        self.assertEqual(extract["quotations"][0]["record_date"], "2025-02-01")
        self.assertEqual(
            self.decide({"values": "tin"}, self.yes, {"counterevidence": "no"})[0],
            "accepted",
        )

    def test_unquoted_value_and_missing_relation(self):
        for value in ("NONE", "iron", "tin\niron"):
            self.assertEqual(self.decide({"values": value})[0], "unsupported")
            self.assertEqual(len(self.packets), 1)
        for dimension in check.DIMENSIONS:
            status, details = self.decide(
                {"values": "tin"}, {**self.yes, dimension: "no"}
            )
            self.assertEqual(
                (status, details["reason"]), ("unsupported", "unproved_" + dimension)
            )
            self.assertEqual(len(self.packets), 2)
        self.draft["source_keys"].append("B")
        self.assertEqual(self.decide()[1]["reason"], "missing_selected_premise")
        self.assertFalse(self.packets)

    def test_conflict_requires_two_quoted_values(self):
        self.draft.update(status="conflict", answer=None, source_keys=["A", "B"])
        self.quotes.append(
            {"key": "B", "number": 2, "text": "Correction: I used iron."}
        )
        self.assertEqual(
            self.decide({"values": "tin\ntin"})[1]["reason"],
            "missing_conflicting_value",
        )
        self.assertEqual(
            self.decide({"values": "tin\niron"}, self.yes, {"counterevidence": "yes"})[
                0
            ],
            "unsupported",
        )

    def test_replay_detects_changed_bindings(self):
        outputs = iter(
            [{"choice": 2}, {"values": "tin"}, self.yes, {"counterevidence": "no"}]
        )
        trace = {"model": "demo", "steps": []}

        def take(step):
            receipt = dict(
                done=True,
                finish="stop",
                raw=json.dumps(next(outputs)),
                tokens_in=1,
                tokens_out=1,
                request_sha256=reader.fingerprint(
                    premise.request(trace["model"], step)
                ),
            )
            trace["steps"].append(receipt)
            return receipt

        quotes = []
        outcome, trace["decision"] = check.walk(self.body, self.draft, take, quotes)
        self.assertEqual(
            check.replay_trace(self.body, self.draft, trace), (outcome, quotes)
        )
        trace["steps"][2]["request_sha256"] = "changed"
        with self.assertRaises(RuntimeError):
            check.replay_trace(self.body, self.draft, trace)
