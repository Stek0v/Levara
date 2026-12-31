import argparse
from contextlib import closing, redirect_stdout
import io
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from benchmark import memory_retrieval_public as bench


class PublicRetrievalTests(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.executescript(bench.SCHEMA)

    def test_longmem_keeps_order_text_and_isolation_without_gold_tags(self):
        text = "word " * 920
        case = {
            "question_id": "id_abs", "question": "HIDDEN QUESTION", "question_type": "test",
            "answer": "HIDDEN GOLD", "answer_session_ids": ["answer_123"],
            "haystack_session_ids": ["answer_123", "other"],
            "haystack_dates": ["2023-02-02", "2024-01-02"],
            "haystack_sessions": [[{"role": "user", "content": text, "has_answer": True}],
                                  [{"role": "assistant", "content": "other"}]],
        }
        bench.import_longmem(self.db, case)
        bench.import_longmem(self.db, {**case, "question_id": "different", "haystack_dates": ["D1", "D2"]})
        records = self.db.execute("SELECT id,collection,key,value FROM corpus ORDER BY collection,key").fetchall()
        self.assertEqual(len(records), 6)
        self.assertEqual(len({r[0] for r in records}), 6)
        self.assertEqual(self.db.execute("SELECT COUNT(*) FROM texts").fetchone()[0], 3)
        for start in (0, 3):
            values = [r[3].split("\n", 1)[1] for r in records[start:start + 2]]
            self.assertEqual("".join(values), "user: " + text)
        for rid, coll, key, value in records:
            for forbidden in ("answer_123", "HIDDEN", "has_answer", "id_abs"):
                self.assertNotIn(forbidden, rid + coll + key + value)

    def test_locomo_only_turns_and_caption_enter_corpus(self):
        case = {"sample_id": "conv", "qa": [{"question": "question", "answer": "GOLD",
                "category": 5, "evidence": ["D1:01; D1:2", "D"]}],
                "conversation": {"session_1_date_time": "Tuesday", "session_1": [
                    {"speaker": "A", "text": "Hi", "blip_caption": "a cat", "dia_id": "D1:1",
                     "img_url": "HIDDEN", "query": "HIDDEN"}]}, "observation": "HIDDEN"}
        bench.import_locomo(self.db, case)
        self.assertEqual(self.db.execute("SELECT value FROM corpus").fetchone()[0], "Tuesday\nA: Hi\na cat")
        self.assertEqual(json.loads(self.db.execute("SELECT gold FROM questions").fetchone()[0]),
                         ["D", "D1:1", "D1:2"])

    def test_unique_evidence_at_five_and_foreign_row_beyond_cutoff(self):
        mapping = {str(i): ref for i, ref in enumerate(["dup", "dup", "dup", "a", "b", "c", "hit", "late"])}
        results = [{"id": rid, "owner_id": "me"} for rid in mapping]
        self.assertEqual(bench.score(["hit", "missing", "late"], results, mapping, "me"),
                         (["dup", "a", "b", "c", "hit"], 1 / 3, 0.2))
        for bad in ({"id": "0", "owner_id": ""}, {"id": "unknown", "owner_id": "me"}):
            with self.assertRaises(ValueError):
                bench.score(["dup"], results + [bad], mapping, "me")

    def test_errors_count_as_zero_and_unlabeled_are_reported(self):
        base = {"gold": ["x"], "missing_gold": [], "top5": [], "error": None,
                "recall_at_5": 0.0, "mrr_at_5": 0.0}
        metrics = bench.summary([base, {**base, "error": "failed", "missing_gold": ["x"]},
                                 {**base, "gold": [], "recall_at_5": None, "mrr_at_5": None},
                                 {**base, "top5": ["x"], "recall_at_5": 1.0, "mrr_at_5": 1.0}])
        self.assertEqual(metrics, {"questions": 4, "scorable": 3, "without_gold": 1,
                                   "missing_gold_references": 1, "errors": 1, "empty_responses": 2,
                                   "recall_at_5": 1 / 3, "mrr_at_5": 1 / 3})

    def test_raw_question_sent_to_mcp_without_gold(self):
        transport = bench.Recall(("127.0.0.1", 12345), {}, 1)
        with patch.object(transport, "rpc", return_value={"structuredContent": {"results": []}}) as rpc:
            self.assertEqual(transport.query("case", "What did I say?"), [])
            rpc.assert_called_once_with("tools/call", {"name": "recall_memory", "arguments":
                                        {"query": "What did I say?", "collection": "case"}})

    def test_compare_rejects_error_even_if_its_summary_claims_success(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "report.json"
            path.write_text(json.dumps({"fixture": {}, "metrics": {},
                                        "rows": [{"error": "HTTP failure"}]}))
            with self.assertRaisesRegex(ValueError, "without query errors"):
                bench.compare(argparse.Namespace(baseline=path, candidate=path))

    def test_seed_requires_authenticated_matching_owner_and_empty_store(self):
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            fixture = sqlite3.connect(folder / "fixture.sqlite3")
            fixture.executescript(bench.SCHEMA)
            bench.add_row(fixture, "case-1", 0, "source", "date", "text")
            fixture.commit()
            fixture.close()
            target = folder / "test.db"
            with closing(sqlite3.connect(target)) as db:
                db.executescript("""CREATE TABLE users(id TEXT);
                    INSERT INTO users VALUES('verified');
                    CREATE TABLE memories(id TEXT PRIMARY KEY,key TEXT,value TEXT,type TEXT,owner_id TEXT,
                        collection_name TEXT,room TEXT,hall TEXT,created_at TEXT,updated_at TEXT);""")
            args = argparse.Namespace(db=target, fixture=folder, owner="unverified")
            with patch.object(bench, "client", return_value=(None, None, "verified")):
                with self.assertRaisesRegex(ValueError, "differs"):
                    bench.seed(args)
                args.owner = None
                bench.seed(args)
                with self.assertRaisesRegex(ValueError, "empty memories"):
                    bench.seed(args)
            with closing(sqlite3.connect(target)) as db:
                self.assertEqual(db.execute("SELECT key,value,owner_id,collection_name FROM memories").fetchall(),
                                 [("r00000000", "date\ntext", "verified", "case-1")])

    def test_streaming_reader_handles_large_unicode_item(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "data.json"
            items = [{"text": "ü" * 1700000}, {"n": 2}]
            path.write_text(json.dumps(items, ensure_ascii=False))
            self.assertEqual(list(bench.json_items(path)), items)

    def test_slices_distinguish_chunk_budget_abstention_and_missing_cases(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            path = root / "fixture.sqlite3"
            case = {"question_id": "case_abs", "question_type": "temporal-reasoning",
                    "haystack_sessions": [[{"role": "user", "content": "X" * 23000}],
                                         [{"role": "user", "content": "other"}]],
                    "haystack_dates": ["d1", "d2"], "haystack_session_ids": ["s1", "s2"],
                    "answer_session_ids": ["s1", "s2"], "question": "when?"}
            with closing(sqlite3.connect(path)) as db:
                db.executescript(bench.SCHEMA)
                bench.import_longmem(db, case)
                db.execute("INSERT INTO manifest VALUES(?)", (json.dumps({"protocol": bench.PROTOCOL}),))
                ids = [r[0] for r in db.execute("SELECT id FROM records ORDER BY key")]
                db.commit()
            row = dict(dataset="longmemeval", qid="case_abs", category="temporal-reasoning",
                       gold=["s1", "s2"], top5=["s1", "s2"], raw_result_ids=ids, error=None)
            report = {"fixture": {"protocol": bench.PROTOCOL, "fixture_sha256": bench.digest_file(path)},
                      "rows": [row], "metrics": {"longmemeval": {}}}
            args = argparse.Namespace(report=root / "report.json", fixture=root)
            args.report.write_text(json.dumps(report))
            with redirect_stdout(io.StringIO()) as output:
                bench.slices(args)
            result = json.loads(output.getvalue())["groups"]["longmemeval"]["abstention_probe"]
            self.assertEqual(result["unique_evidence@5"]["hit_all"], 1)
            self.assertEqual(result["raw_records@5"]["coverage"], .5)
            self.assertEqual(result["raw_records@5"]["hit_all"], 0)
            self.assertEqual(result["raw_records@10"]["hit_all"], 1)
            report["rows"] = []
            args.report.write_text(json.dumps(report))
            with self.assertRaisesRegex(ValueError, "missing questions"):
                bench.slices(args)
        self.assertEqual(bench.evidence_metrics([(set(), [])], 5)["hit_any"], None)
        self.assertEqual(bench.evidence_metrics([({"a"}, [])], 5)["coverage"], 0)


if __name__ == "__main__":
    unittest.main()
