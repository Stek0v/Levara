from pathlib import Path
import sys
import unittest
from unittest.mock import patch

with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
    import evidence_gate as gate


class EvidenceGateTests(unittest.TestCase):
    def setUp(self):
        self.packet = {
            "question": "Which dock serves the shuttle?",
            "status": "answer", "answer": "Pier [1]",
            "sources": ["The shuttle uses line A. Line A uses Pier.", "The shuttle now uses line B."],
            "claims": [{"text": "Pier", "excerpts": [[1, "Line A uses Pier."]]}],
        }

    def test_excerpt_stage_cannot_borrow_missing_link(self):
        _, data, _ = gate.spec(self.packet, "excerpts")
        self.assertNotIn("shuttle uses line A", str(data))
        _, data, _ = gate.spec(self.packet, "packet")
        self.assertNotIn("claims", data)
        self.assertNotIn("status", data)
        self.assertEqual(len(data["records"]), 2)
        verdict = dict.fromkeys(gate.CHECKS, True)
        verdict["premises"] = ["A uses Pier"]
        for field in gate.CHECKS:
            self.assertFalse(gate.passes(self.packet, "excerpts", {**verdict, field: False}))
        self.assertFalse(gate.passes(self.packet, "excerpts", {**verdict, "links": "true"}))
        self.assertFalse(gate.passes(self.packet, "excerpts", {**verdict, "premises": []}))

    def test_packet_requires_matching_status_and_cited_premises(self):
        for status, ids in (("answer", [2]), ("conflict", [1, 2]), ("answer", [1, 1]), ("answer", [True])):
            verdict = {"status": status, "sources": ids, "explanation": "Line changed."}
            self.assertFalse(gate.passes(self.packet, "packet", verdict))
        self.packet["status"] = "conflict"
        with self.assertRaises(ValueError):
            gate.validate(self.packet)

    def test_structural_check_blocks_extra_text_and_fabricated_quote(self):
        self.assertEqual(gate.validate(self.packet), {1})
        self.packet["answer"] += " It cost five dollars."
        with self.assertRaises(ValueError):
            gate.validate(self.packet)
        self.packet["answer"] = "Pier [1]"
        self.packet["claims"][0]["excerpts"][0][1] = "Line B uses Pier."
        with self.assertRaises(ValueError):
            gate.validate(self.packet)

    def test_frozen_probe_pairs_and_dev_inputs(self):
        _, packets, ids = gate.inputs("dev")
        self.assertEqual((len(packets), len(ids)), (75, 222))
        _, packets, ids = gate.inputs("fresh")
        self.assertEqual((len(packets), len(ids)), (24, 24))
        probes = gate.audit.load(gate.FRESH)
        pairs = {r["pair"] for r in probes}
        self.assertEqual(len(pairs), 12)
        for pair in pairs:
            members = [r for r in probes if r["pair"] == pair]
            self.assertEqual(sorted(r["valid"] for r in members), [False, True])
            self.assertEqual(len({r["packet"]["question"] for r in members}), 1)
