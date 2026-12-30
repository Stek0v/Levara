import json
from collections import Counter, defaultdict
from datetime import date, timedelta
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from benchmark import dialogue_pairs as d


class DialoguePairTest(unittest.TestCase):
    def test_all_labels_are_supported_or_withheld_in_the_materialized_packet(self):
        families = Counter()
        statuses = Counter()
        dates = {1: -1, 3: 2, 5: -2, 7: -3}
        paired_numbers = [94 - 27, 350 // 80, 78 - 35, 14 * 17, 31 - 19, 17 + 23, (71 - 8) // 6, 48 * 100 // 80]
        for p in d.load_pairs():
            size = d.session_count(p)
            background = ("test", "history", [(str(i), [("user", f"Background {i}")]) for i in range(size)])
            for packet, gold in d.render(p, background):
                with self.subTest(pair=p["id"], arm=gold["variant"]):
                    families[gold["family"]] += 1
                    statuses[gold["status"]] += 1
                    self.assertEqual(set(packet), {"id", "question", "question_date", "messages"})
                    messages = {m["key"]: m for m in packet["messages"]}
                    self.assertTrue(
                        all(set(m) == {"key", "session", "date", "role", "text"} for m in messages.values())
                    )
                    self.assertEqual(len(messages), len(packet["messages"]))
                    self.assertTrue(set(gold["evidence"]) <= messages.keys())
                    self.assertEqual(gold["status"] == "answer", bool(gold["answers"]))
                    self.assertEqual(gold["status"] == "unknown", not gold["evidence"])
                    if gold["status"] == "conflict":
                        self.assertGreaterEqual(len(gold["evidence"]), 2)
                    raw = d.encoded(packet)
                    self.assertNotIn(p["id"], raw)
                    self.assertNotIn("background_sessions", raw)
                    num = int(p["id"][-2:])
                    if p["family"] == 1:
                        m2 = messages[d.alias(p["id"], "record", "m2")]
                        self.assertEqual(m2["role"] == "user", gold["status"] == "answer")
                    if p["family"] == 6:
                        m2date = date.fromisoformat(messages[gold["evidence"][0]]["date"])
                        expected = (
                            (m2date + timedelta(days=dates[num])).isoformat()
                            if num in dates
                            else str((date.fromisoformat(packet["question_date"]) - m2date).days)
                        )
                        self.assertEqual(gold["answers"], [expected])
                    if p["family"] == 10 and gold["answers"]:
                        self.assertEqual(gold["answers"], [str(paired_numbers[num - 1])])
                    if p["family"] == 12:
                        key = d.alias(p["id"], "record", "m3")
                        if p["edit"]["field"] == "scope":
                            self.assertEqual(key in messages, gold["status"] == "answer")
                            if key not in messages:
                                self.assertNotIn(p["messages"][2]["text"], raw)
                        else:
                            self.assertTrue(all(len(m["text"]) <= p["visible_chars"] for m in messages.values()))
                            decisive = next(v["answers"][0] for v in (p["a"], p["b"]) if v["status"] == "answer")
                            self.assertEqual(
                                decisive.casefold() in messages[key]["text"].casefold(), gold["status"] == "answer"
                            )
        self.assertEqual(families, dict.fromkeys(range(1, 13), 16))
        self.assertEqual(statuses, {"answer": 152, "unknown": 32, "conflict": 8})

    def test_export_separates_splits_and_preserves_background_across_arms(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            docs = [
                {
                    "sample_id": str(n),
                    "conversation": {
                        "speaker_a": "Cal",
                        "speaker_b": "Pat",
                        **{
                            f"session_{s}": [{"speaker": "Cal", "text": f"local dialogue {n} session {s}"}]
                            for s in range(1, 26)
                        },
                    },
                }
                for n in range(2)
            ]
            (root / "locomo.json").write_text(json.dumps(docs))
            docs = [
                {
                    "question_id": f"item_{n}",
                    "answer": "DO_NOT_EXPOSE_REFERENCE",
                    "haystack_session_ids": [f"sid_{s}" for s in range(50)],
                    "haystack_sessions": [
                        [{"role": "user", "content": f"long history {n} session {s}"}] for s in range(50)
                    ],
                }
                for n in range(70)
            ]
            (root / "longmemeval.json").write_text(json.dumps(docs))
            paths = {dataset: ("unused", d.digest_file(root / (dataset + ".json"))) for dataset in d.SOURCES}
            with patch.dict(d.SOURCES, paths):
                first = d.export(root, root / "first")
                second = d.export(root, root / "second")
            self.assertEqual(first, second)
            self.assertEqual(first["questions_by_sessions"], {4: 96, 24: 48, 48: 48})
            packet_lines = (root / "first" / "visible.jsonl").read_text().splitlines()
            labels = [json.loads(s) for s in (root / "first" / "gold.jsonl").read_text().splitlines()]
            self.assertEqual(len(packet_lines), 192)
            histories = defaultdict(set)
            texts = defaultdict(set)
            filler_by_pair = {}
            for line, gold in zip(packet_lines, labels, strict=True):
                self.assertNotIn("DO_NOT_EXPOSE_REFERENCE", line)
                self.assertNotIn("has_answer", line)
                packet = json.loads(line)
                self.assertEqual(packet["id"], gold["id"])
                bg = [
                    m for m in packet["messages"] if "local dialogue" in m["text"] or "long history" in m["text"]
                ]
                if gold["variant"] == "a":
                    filler_by_pair[gold["pair"]] = bg
                else:
                    self.assertEqual(filler_by_pair[gold["pair"]], bg)
                histories[gold["split"]].add((gold["background_dataset"], gold["background_history"]))
                texts[gold["split"]].update(m["text"] for m in bg)
            self.assertTrue(histories["dev"].isdisjoint(histories["holdout"]))
            self.assertTrue(texts["dev"].isdisjoint(texts["holdout"]))
            with self.assertRaisesRegex(ValueError, "must be new"):
                d.export(root, root / "first")
