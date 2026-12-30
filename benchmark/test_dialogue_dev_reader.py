import unittest

from benchmark.dialogue_dev_reader import CHAR_LIMIT, select_packet


class DevReaderTests(unittest.TestCase):
    def test_only_visible_matching_text_date_and_role_reach_reader(self):
        base = {"id": "a", "question": "Где велосипеды?", "question_date": "2030-01-10"}
        messages = [
            {"key": f"source-{i}", "date": "2030-01-01", "role": "user", "text": "Велосипед у ворот."}
            for i in range(7)
        ]
        messages.insert(0, {"key": "outside-prefix", "date": "2030-01-01", "role": "user",
                            "text": " " * CHAR_LIMIT + " велосипеды "})
        result = select_packet({**base, "messages": messages, "answers": ["secret"], "family": "hidden"})
        self.assertEqual(result["message_ids"], [f"source-{i}" for i in range(6)])
        self.assertEqual(result["packet"], {"question": base["question"], "question_date": base["question_date"],
                                           "records": [{"key": f"R{i}", "value": "2030-01-01\nuser: Велосипед у ворот."}
                                                       for i in range(1, 7)]})
        empty = select_packet({**base, "question": "!!!", "messages": messages})
        self.assertEqual(empty["message_ids"], [])
