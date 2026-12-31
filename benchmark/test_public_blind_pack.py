import unittest

from .public_blind_pack import choose


class BlindPackTests(unittest.TestCase):
    def test_visible_facets_only_within_whole_record_budget(self):
        ranked = ["a" * 30, "lake", "lake", "bridge", "z", "y", "w", "v"]
        def tokens(texts):
            return 2 + sum(1 + len(text) for text in texts)
        selected, used = choose("lake bridge", ranked, 15, tokens)
        self.assertEqual((selected, used), ([1, 3], 14))
        selected, used = choose("", ranked, 100, tokens)
        self.assertEqual(selected, list(range(5)))
        self.assertEqual(choose("", ranked, 2, tokens), ([], 2))
        with self.assertRaises(ValueError):
            choose("", ranked, 1, tokens)
