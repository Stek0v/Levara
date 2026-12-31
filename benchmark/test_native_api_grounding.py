import unittest

from benchmark.native_api_grounding import adjudicate, packet_id, project


class GroundingTests(unittest.TestCase):
    def setUp(self):
        self.native = {"executed": True, "scope_ok": True, "status": "answer"}
        self.body = {
            "answer": "07:05 [1]",
            "chunks": [{"id": "s", "metadata": {"text": "Effective yesterday. Departure is 07:05."}}],
            "evidence_ids": ["s"], "cited_evidence_ids": ["s"],
            "answer_claims": [{"text": "07:05", "citations": [{"source_id": "s", "quote": "Effective yesterday."}]}]
        }

    def project(self):
        return project("When does the ferry leave?", {"http": {"body": self.body}}, self.native)

    def test_exact_excerpt_can_fail_when_whole_record_confirms_value(self):
        packet, failure = self.project()
        self.assertIsNone(failure)
        self.assertEqual(packet["claims"][0]["excerpts"], [[1, "Effective yesterday."]])
        key = packet_id(packet)
        index = {"reader": [{"id": "q", "status": "answer", "strict": True, "status_ok": True, "expected": "answer",
                             "auto": None, "blind_id": key}]}
        review = {key: {"disposition": "answer", "verdict": "insufficient_citation", "reason": "Only an effective date."}}
        result = adjudicate(index, review)["reader"]["total"]
        self.assertEqual((result["strict"], result["grounded"]), (1, 0))
        with self.assertRaises(ValueError):
            adjudicate(index, {})

    def test_fabricated_excerpt_or_reference_fails(self):
        self.body["answer_claims"][0]["citations"][0]["quote"] = "Arrives 07:05."
        self.assertEqual(self.project()[1], "invalid_excerpt")
        self.body["answer"] = "07:05 [3]"
        self.assertEqual(self.project()[1], "invalid_reference")

    def test_noncanonical_marker_does_not_reference_two_sources(self):
        del self.body["answer_claims"]
        self.body["answer"] = "Two values [1,2]"
        del self.body["cited_evidence_ids"]
        packet, failure = self.project()
        self.assertIsNone(failure)
        self.assertEqual(packet["references"], [])

    def test_reference_packet_exposes_missed_records_only_for_truth_check(self):
        packet, failure = project("When?", {"http": {"body": self.body}}, self.native, [
            self.body["chunks"][0]["metadata"]["text"], "Revised schedule starts today, 08:05."
        ])
        self.assertIsNone(failure)
        self.assertEqual(packet["outside_packet"], ["Revised schedule starts today, 08:05."])
        self.assertEqual(packet["references"], [1])

    def test_grounded_conflict_can_have_wrong_transport_status(self):
        index = {"reader": [{"id": "q", "status": "answer", "strict": False, "status_ok": False, "expected": "conflict",
                             "auto": None, "blind_id": "x"}]}
        result = adjudicate(index, {"x": {"disposition": "conflict", "verdict": "supported",
                                          "reason": "Both current registers explicitly disagree."}})["reader"]["total"]
        self.assertEqual((result["grounded"], result["grounded_with_status"]), (1, 0))

    def test_no_credit_for_wrong_canonical_refusal_or_missing_link(self):
        rows = [
            {"id": "a", "status": "unknown", "strict": False, "status_ok": False, "expected": "answer", "auto": "canonical_refusal", "blind_id": None},
            {"id": "b", "status": "unknown", "strict": True, "status_ok": True, "expected": "unknown", "auto": "canonical_refusal", "blind_id": None},
            {"id": "c", "status": "answer", "strict": True, "status_ok": True, "expected": "answer", "auto": None, "blind_id": "x"}
        ]
        review = {"x": {"disposition": "answer", "verdict": "missing_link", "reason": "The badge is cited without its owner."}}
        self.assertEqual(adjudicate({"reader": rows}, review)["reader"]["total"]["grounded"], 1)
