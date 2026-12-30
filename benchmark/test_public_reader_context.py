from contextlib import closing
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

if __package__:
    from . import public_reader_context as ctx
else:
    import public_reader_context as ctx


class PublicReaderContextTests(unittest.TestCase):
    def test_cohort_spreads_conversations_and_prioritizes_refusal_label(self):
        qs = {("locomo", conv + "/" + str(i)): (conv, "1", "question", [])
              for conv in ("a", "b", "c") for i in range(5)}
        qs[("longmemeval", "hidden_abs")] = ("collection", "temporal-reasoning", "question", [])
        qs[("longmemeval", "hidden")] = ("collection", "temporal-reasoning", "question", [])
        chosen = ctx.select(qs, 3, "fixed")
        self.assertEqual(len(chosen), 5)
        self.assertEqual({q.split("/")[0] for d, q in chosen if d == "locomo"}, {"a", "b", "c"})
        self.assertEqual(ctx.question_group("longmemeval", "hidden_abs", "temporal-reasoning"), "abstention")
        self.assertEqual(chosen, ctx.select(dict(reversed(list(qs.items()))), 3, "fixed"))
        self.assertEqual(ctx.select(qs, 0, "fixed"), set(qs))
        with self.assertRaises(ValueError):
            ctx.select(qs, -1, "fixed")

    def test_annotated_turns_fallback_and_near_miss_without_teacher_fields(self):
        case = {
            "answer_session_ids": ["answer_secret", "unmarked", "missing"],
            "haystack_session_ids": ["decoy", "answer_secret", "unmarked"],
            "haystack_dates": ["D1", "D2", "D3"],
            "haystack_sessions": [
                [{"role": "user", "content": "DECOY"}],
                [{"role": "user", "content": "context", "has_answer": False},
                 {"role": "assistant", "content": "fact", "has_answer": True}],
                [{"role": "user", "content": "no turn labels"}],
            ],
            "answer": "REFERENCE DO NOT REVEAL",
        }
        pairs, flags = ctx.longmem_oracle(case, False)
        visible, ids = ctx.pack(pairs)
        self.assertEqual(visible, [{"key": "R1", "value": "D2\nassistant: fact"},
                                   {"key": "R2", "value": "D3\nuser: no turn labels"}])
        self.assertEqual(ids, ["1/answer_secret/1", "2/unmarked"])
        self.assertCountEqual(flags, ["unmarked_session:unmarked", "missing_session:missing"])
        near, flags = ctx.longmem_oracle(case, True)
        visible, ids = ctx.pack(near)
        self.assertEqual(visible[0]["value"], "D2\nuser: context\nassistant: fact")
        self.assertEqual(flags, ["missing_session:missing"])
        for tag in ("answer_secret", "has_answer", "REFERENCE", "DECOY"):
            self.assertNotIn(tag, str(visible))

    def test_same_question_gets_captured_physical_order_and_scoped_annotated_turns(self):
        history = {"sample_id": "demo", "qa": [{"question": "Where?", "category": 5,
                   "adversarial_answer": "FOIL", "evidence": ["D1:2", "missing"]}],
                   "conversation": {"session_1_date_time": "Monday", "session_1": [
                       {"dia_id": "D1:1", "speaker": "A", "text": "first"},
                       {"dia_id": "D1:2", "speaker": "B", "text": "second", "blip_caption": "a cat"}]}}
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            with closing(sqlite3.connect(root / "fixture.sqlite3")) as db:
                db.executescript(ctx.public.SCHEMA)
                ctx.public.import_locomo(db, history)
                ids = [r[0] for r in db.execute("SELECT id FROM records ORDER BY key DESC")]
                db.commit()
            (root / "locomo.json").write_text(json.dumps([history]))
            (root / "longmemeval.json").write_text("[]")
            report = root / "report.json"
            report.write_text("{}")
            key = ("locomo", "demo/0")
            questions = {key: (ctx.public.collection_for("locomo", "demo"), "5", "Where?", ["D1:2", "missing"])}
            with patch.object(ctx, "capture", return_value=(questions, {key: ids})), patch.object(
                    ctx.public, "cached_source", side_effect=lambda cache, d: cache / (d + ".json")):
                row, = ctx.prepare(root, root, report, 0, "seed")
            self.assertEqual(row["retrieved_ids"], ids)
            self.assertEqual(row["retrieved_refs"], ["D1:2", "D1:1"])
            self.assertEqual(row["retrieved"][0], row["oracle"][0])
            self.assertEqual(row["oracle"], [{"key": "R1", "value": "Monday\nB: second\na cat"}])
            self.assertEqual(row["oracle_flags"], ["missing_turn:missing"])
            self.assertEqual(row["answers"], [])
            self.assertNotIn("FOIL", str(row))


if __name__ == "__main__":
    unittest.main()
