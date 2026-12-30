from pathlib import Path
import sys
import unittest
from unittest.mock import patch


class ReaderLoadTests(unittest.TestCase):
    def test_failed_transport_and_empty_generation_remain_in_denominator(self):
        with patch.object(sys, "path", [str(Path(__file__).parent), *sys.path]):
            from native_api_reader_load import measure, qa

        chunks = [{"id": "record"}]
        question = {"owner": "reader", "text": "Which boat?", "id": "q"}
        visible = {"questions": [question]}
        session = {"users": {"reader": {"token": "local-test"}}}
        replies = [
            RuntimeError("HTTP 503"),
            {"chunks": chunks, "abstain_reason": "generation_unavailable", "answer": ""},
            {"chunks": chunks, "answer": "Otter [1]"},
        ]
        with patch.object(qa, "api", side_effect=replies):
            run = measure("http://localhost", visible, session, "RAG_COMPLETION", 1, 3, {})
        self.assertEqual(run["errors"], 2)
        self.assertEqual(len(run["samples"]), 3)
        self.assertEqual(run["p95_ms"], run["samples"][2]["ms"])

        with patch.object(qa, "api", return_value=chunks):
            run = measure("http://localhost", visible, session, "CHUNKS", 1, 1, {})
        self.assertEqual(run["samples"][0]["source_ids"], ["record"])
