import unittest
from .factual_quality import InfrastructureError
from copy import deepcopy
from unittest.mock import patch
from .native_api_quality import dated, measured, paired_changes, score_case, run


class NativeQualityTest(unittest.TestCase):
    def test_score_requires_authorized_exact_citations_and_semantic_status(self):
        source = dict(key="k", day="2044-01-01", speaker="Bo", owner="o", text="The fee is 42.")
        other = dict(source, owner="p", key="x", text="The fee is 67.")
        extra = dict(source, key="z", text="It rained.")
        key = dict(id="new", owner="o", text="How much?")
        label = dict(pair="p", status="answer", terms=["42"], sources=["k"])
        http = dict(answer="42 [1]", abstained=False, answer_status="answer", cited_evidence_ids=["c"],
                    evidence_ids=["c", "d"], chunks=[dict(id="c", metadata={"text": dated(source)}),
                                                     dict(id="d", metadata={"text": dated(extra)})])
        def check(body, gold=label):
            row = {"id":"new", "mcp":{"ms":1, "body":{"results":[dict(key="k", owner_id="u", value=dated(source))]}},
                   "http":{"ms":1,"body":body}}
            return score_case(row, key, gold, [source, other, extra], "u")
        self.assertTrue(check(http)["strict"])
        for answer, ids in [("42 [3]", ["c"]), ("42 [2]", ["c"]), ("42 [1] [2]", ["c","d"]), ("142 [1]", ["c"])]:
            self.assertFalse(check(dict(http, answer=answer, cited_evidence_ids=ids))["strict"])
        foreign = deepcopy(http)
        foreign["chunks"][1]["metadata"]["text"] = dated(other)
        self.assertFalse(check(foreign)["scope_ok"])
        unknown = dict(label, status="unknown", sources=[], terms=[])
        reply = dict(http, answer_status="unknown", answer="Insufficient evidence", cited_evidence_ids=[],
                     abstained=True, abstain_reason="insufficient_evidence")
        self.assertTrue(check(reply, unknown)["strict"])
        for bad in (dict(reply, abstained=False), dict(reply, abstain_reason="generation_unavailable"), {}):
            result = check(bad, unknown)
            self.assertFalse(result["strict"])
            self.assertFalse(result["exact_citations"])
            self.assertFalse(result["valid_citations"])
        for status in ("invalid","unavailable"):
            self.assertFalse(check(dict(reply, answer_status=status), unknown)["exact_citations"])
        self.assertFalse(check(dict(reply, answer="   "), unknown)["exact_citations"])
        self.assertFalse(check(dict(http, cited_evidence_ids=[], answer="42"), unknown)["exact_citations"])


    def test_inference_sends_only_visible_fields_once_per_api(self):
        q = {"id": "blind", "owner": "east", "text": "Which pass?", "expected": "private oracle"}
        session = {"users": {"east": {"id": "u", "token": "t"}}, "ingest": {}}
        with patch("benchmark.native_api_quality.mcp", return_value={"results": []}) as mcp, \
                patch("benchmark.native_api_quality.api", return_value={}) as http:
            receipt = run("http://localhost:54321", {"questions": [q]}, session)
        self.assertEqual(mcp.call_count, 1)
        self.assertEqual(http.call_count, 1)
        self.assertEqual(mcp.call_args.args[3], {"query": "Which pass?", "collection": "native-dialogues",
                                                "room": "archive", "hall": "fact"})
        self.assertEqual(http.call_args.args[2], {"query_text": "Which pass?", "query_type": "RAG_COMPLETION",
                                                 "collection": "entities", "top_k": 5, "strict_grounded": True})
        self.assertEqual(receipt["rows"][0]["id"], "blind")


    def test_disagreeing_physical_identity_order_text_and_inference_code(self):
        meta = {k: "stable" for k in ("protocol_sha256", "visible_sha256", "gold_sha256", "inference_sha256", "scorer_sha256")}
        row = {"id": "q", "model_packet_sha256": "s", "physical_ids": ["c1","c2"], "mcp_keys":[], "context_keys":[]}
        row.update(dict.fromkeys(("strict", "status_ok", "value_and_status", "exact_citations"), True))
        a = {**meta, "rows":[row]}
        self.assertEqual(paired_changes(a,a)["different_or_unverified_model_packets"], [])
        for alternative in (dict(row, model_packet_sha256="different"), dict(row, model_packet_sha256=None),
                            dict(row, physical_ids=["c2","c1"])):
            self.assertEqual(paired_changes(a, {**a, "rows":[alternative]})["different_or_unverified_model_packets"], ["q"])
        with self.assertRaises(ValueError):
            paired_changes(a, dict(a, inference_sha256="changed"))
        def failed_mcp():
            raise InfrastructureError("JSON-RPC error")
        self.assertEqual(measured(failed_mcp)["error"], "JSON-RPC error")
