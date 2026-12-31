import unittest

from .public_pool_coverage import check_ids, pool_result, required_chunks


class PoolCoverageTests(unittest.TestCase):
    def test_full_message_spanning_chunks_and_repeated_session_ids(self):
        # Marked content starts at character 4095, spanning a chunk boundary by one character.
        first = [{"role": "user", "content": "x" * 4082}, {"role": "user", "content": "ABC", "has_answer": True}]
        second = [{"role": "user", "content": "another", "has_answer": True}]
        history = dict(answer_session_ids=["same"], haystack_session_ids=["same", "same"], haystack_dates=["d1", "d2"],
                       haystack_sessions=[first, second])
        text = "user: " + first[0]["content"] + "\nuser: ABC"
        self.assertEqual(text.index("ABC"), 4095)
        corpus = [("a", "same", "d1\n" + text[:4096]), ("b", "same", "d1\n" + text[4096:]),
                  ("c", "same", "d2\nuser: another")]
        self.assertEqual(required_chunks(history, corpus), {"a", "b", "c"})
        second[0].pop("has_answer")
        self.assertIsNone(required_chunks(history, corpus))

    def test_coverage_token_limit_and_scope_are_separate(self):
        self.assertFalse(pool_result(["x", "y"], {"x", "z"}, 2, len)["full"])
        result = pool_result(list("abcdef"), set("abcdef"), 100, len)
        self.assertTrue(result["full"])
        self.assertFalse(result["slots_fit"])
        self.assertFalse(pool_result(["x", "y"], {"x", "y"}, 1, len)["rank_order_witness_fit"])
        for ids in (["x", "x"], ["x", "outside"]):
            with self.assertRaises(ValueError):
                check_ids(ids, {"x", "y"}, 20)
