import json
from unittest import TestCase
from unittest.mock import Mock, patch

from .evidence_reader import decision, generate, recheck_refusal, statements


class EvidenceReaderTests(TestCase):
    def setUp(self):
        self.packet = {"question": "What is the deposit?", "question_date": "2024-03-12", "records": [
            {"key": "R1", "value": "2024-02-01\nuser: A deposit of 18 EUR is due. First plan."},
            {"key": "R2", "value": "2024-02-03\nuser: A deposit of 21 EUR is due."}]}
        self.spans = statements(self.packet)

    def test_refusal_recovery_requires_finished_scoped_witness_with_exact_value(self):
        unknown = dict(status="unknown", answer=None, source_keys=[], quotes={})
        draft = dict(status="answer", answer="18 EUR", source_keys=["R2"], quotes={})
        def receipt(reply):
            return dict(raw=json.dumps(reply), reply=reply, valid=True, tokens_in=7, tokens_out=2, stop="stop")
        for ids, stop, expected in [(["R1.1"], "stop", ["R1"]), ([], "stop", []),
                                    (["R2.1"], "stop", []), (["R8.1"], "stop", []),
                                    (["R1.1"], "length", []), (["R1.1", "R1.1"], "stop", [])]:
            review = dict(raw=json.dumps({"sentences": ids}), tokens_in=10, tokens_out=3, stop=stop)
            with self.subTest(ids=ids, stop=stop), patch("benchmark.evidence_reader.generate", return_value=receipt(unknown)), \
                    patch("benchmark.public_reader.generate", return_value=receipt(draft)), \
                    patch("benchmark.evidence_reader.resolve_review", return_value=review):
                result = recheck_refusal(None, "", "model", self.packet)
                self.assertEqual(result["reply"]["source_keys"], expected)
                self.assertEqual(result["reply"]["status"], "answer" if expected else "unknown")
                self.assertEqual(result["tokens_in"], 24)
                self.assertEqual(json.loads(result["recheck"]["initial_raw"]), unknown)

    def test_missing_or_supported_with_scoped_witnesses(self):
        self.assertEqual(decision({"decision": "missing", "need": "inspection result"}, self.spans), ("unknown", []))
        self.assertEqual(decision({"decision": "supported", "facts": [{"need": "deposit", "sentence": "R1.1"}]},
                                  self.spans), ("supported", ["R1"]))
        with self.assertRaises(KeyError):
            decision({"decision": "supported", "facts": [{"need": "deposit", "sentence": "R8.1"}]}, self.spans)
        self.assertEqual(self.spans["R1.1"], ("R1", "2024-02-01", "user", "A deposit of 18 EUR is due."))

    def test_conflict_requires_two_distinct_scoped_verbatim_values(self):
        def check(second, first="18 EUR"):
            return decision({"decision": "conflict", "property": "deposit",
                             "claims": [{"sentence": "R1.1", "value": first}, second]}, self.spans)
        second = {"sentence": "R2.1", "value": "21 EUR"}
        self.assertEqual(check(second), ("conflict", ["R1", "R2"]))
        for wrong in ("2", "12 EUR", "foreign"):
            with self.assertRaises(ValueError):
                check({**second, "value": wrong})
        with self.assertRaises(ValueError):
            check({"sentence": "R1.2", "value": "First"})
        with self.assertRaises(ValueError):
            check({**second, "value": "deposit"}, first="deposit")

    def test_longer_description_of_same_value_is_not_a_contradiction(self):
        spans = {"A": ("R1", "", "", "The charge is 12 EUR."), "B": ("R2", "", "", "The charge is 12.")}
        with self.assertRaises(ValueError):
            decision({"decision": "conflict", "property": "charge", "claims": [
                {"sentence": "A", "value": "12 EUR"}, {"sentence": "B", "value": "12"}]}, spans)

    def test_answer_keeps_proof_for_every_operand_and_saves_composer_output(self):
        facts = [{"need": "first", "sentence": "R1.1"}, {"need": "second", "sentence": "R2.1"}]
        trace = dict(method="premises", raw=json.dumps({"decision": "supported", "facts": facts}),
                     stop="stop", tokens_in=40, tokens_out=10)
        original = dict(answer="39", status="answer", source_keys=["R2"], quotes={})
        composer = dict(raw=json.dumps(original), reply=original, valid=True, stop="stop", tokens_in=60, tokens_out=4)
        with patch("benchmark.evidence_reader.resolve_review", return_value=trace), \
                patch("benchmark.public_reader.generate", return_value=composer):
            result = generate(None, "http://localhost", "test", self.packet)
        self.assertEqual(result["reply"]["source_keys"], ["R1", "R2"])
        self.assertEqual(json.loads(result["composer_raw"]), original)
        self.assertEqual(result["tokens_in"], 100)

    def test_opposite_signs_and_negation_can_certify_a_conflict(self):
        for a, b in [("-3", "3"), ("not ready", "ready")]:
            spans = {"A": ("R1", "", "", "The value is " + a), "B": ("R2", "", "", "The value is " + b)}
            proof = {"decision": "conflict", "property": "state", "claims": [
                {"sentence": "A", "value": a}, {"sentence": "B", "value": b}]}
            self.assertEqual(decision(proof, spans), ("conflict", ["R1", "R2"]))
        with self.assertRaises(ValueError):
            decision({"decision": "conflict", "property": "temperature", "claims": [
                {"sentence": "A", "value": "3"}, {"sentence": "B", "value": "5"}]},
                {"A": ("R1", "", "", "-3"), "B": ("R2", "", "", "5")})

    def test_composer_conflict_requires_its_own_certificate(self):
        facts = [{"need": "first", "sentence": "R1.1"}, {"need": "second", "sentence": "R2.1"}]
        trace = dict(method="premises", raw=json.dumps({"decision": "supported", "facts": facts}),
                     stop="stop", tokens_in=5, tokens_out=5)
        raw = dict(status="conflict", source_keys=["R1", "R2"], answer=None, quotes={})
        composer = dict(raw=json.dumps(raw), reply=raw, valid=True, stop="stop", tokens_in=5, tokens_out=5)
        with patch("benchmark.evidence_reader.resolve_review", return_value=trace), \
                patch("benchmark.public_reader.generate", return_value=composer):
            result = generate(None, "", "", self.packet)
        self.assertFalse(result["valid"])
        self.assertEqual(result["stop"], "unverified_conflict")
        self.assertEqual(json.loads(result["composer_raw"]), raw)

    def test_unfinished_or_malformed_review_cannot_earn_abstention(self):
        session = Mock()
        output = {"message": {"content": json.dumps({"decision": "missing", "need": ""})},
                  "done": True, "done_reason": "stop", "prompt_eval_count": 100, "eval_count": 12}
        session.post.return_value.json.return_value = output
        for stop in ("stop", "length"):
            output["done_reason"] = stop
            row = generate(session, "http://localhost", "reader", self.packet, review_model="checker")
            self.assertFalse(row["valid"])
            self.assertEqual(row["stop"], "invalid_proof")
        self.assertEqual(session.post.call_count, 2)
        self.assertEqual(session.post.call_args.kwargs["json"]["model"], "checker")
