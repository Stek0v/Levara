import unittest

from benchmark.public_reader_neighbors import choose, session_positions


class NeighborSelectionTests(unittest.TestCase):
    def test_same_occurrence_and_collection_budget_and_ties(self):
        ids = ["a", "b", "c", "d", "e"]
        rows = [("before", "repeated", "r"), ("a", "repeated", "r"), ("after", "repeated", "r"),
                ("b", "same", "r"), ("foreign", "same", "r"),
                ("c", "other", "r"), ("d", "other", "r"), ("e", "other", "r")]
        sessions = [0, 0, 0, 1, 2, 3, 3, 3]
        def count(records):
            return sum(len(r["key"] + r["value"]) for r in records)
        picked, budget, used, src = choose("r", ids, rows, sessions, count)
        self.assertEqual((picked, budget, used), (["a", "b", "c", "d", "after"], 15, 15))
        self.assertEqual(src, [{"id": "after", "anchor_id": "a", "offset": 1}])
        rows[0] = ("before", "repeated", "over budget")
        rows[2] = ("after", "repeated", "also too long")
        self.assertEqual(choose("r", ids, rows, sessions, count), (ids, 15, 15, []))
        with self.assertRaises(ValueError):
            choose("r", [*ids[:4], "unscoped"], rows, sessions, count)
        with self.assertRaises(ValueError):
            choose("r", ["a", "a"], rows, sessions, count)

    def test_adjacent_identical_session_ids_are_distinct_occurrences(self):
        history = {"haystack_session_ids": ["same", "same"], "haystack_sessions": [
            [{"role": "user", "content": "x"*4091}], [{"role": "user", "content": "y"}]]}
        self.assertEqual(session_positions(history), [0, 0, 1])
        rows = [("first", "same", "a"), ("anchor", "same", "a"), ("outside", "same", "target"),
                ("b", "B", "b"), ("c", "C", "c"), ("d", "D", "d"), ("e", "E", "e")]
        ids = ["anchor", "b", "c", "d", "e"]
        result = choose("target", ids, rows, [0, 0, 1, 2, 3, 4, 5], len)
        self.assertEqual(result[0][-1], "first")
        self.assertEqual(result[3][0]["offset"], -1)

    def test_prefers_matching_neighbor_and_replaces_fourth_when_fifth_cannot_fit(self):
        rows = [("a", "session", "a"), ("x", "session", "x"), ("b", "other", "b"),
                ("y", "other", "Rome"), ("c", "third", "c"), ("d", "fourth", "seven"),
                ("e", "fifth", "e")]
        sessions = [0, 0, 1, 1, 2, 3, 4]
        def count(records):
            return sum(len(r["value"]) for r in records)
        picked, budget, used, src = choose("Rome?", ["a","b","c","d","e"], rows, sessions, count)
        self.assertEqual((picked, budget, used), (["a", "b", "c", "y", "e"], 9, 8))
        self.assertEqual(src, [{"id": "y", "anchor_id": "b", "offset": 1}])
