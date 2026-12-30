import sqlite3
import unittest
from contextlib import closing

from .public_wide_pool import ranked_scope


class WidePoolTests(unittest.TestCase):
    def test_only_scoped_visible_text_can_rank_and_ties_use_physical_order(self):
        with closing(sqlite3.connect(":memory:")) as db:
            db.execute("CREATE TABLE corpus (collection, key, id, value)")
            db.executemany("INSERT INTO corpus VALUES (?,?,?,?)", [
                ("a", "002", "second", "red ribbons"), ("b", "001", "foreign", "RIBBON"),
                ("a", "001", "first", "red ribbons"), ("a", "003", "ribbon", "blue mug"),
            ])
            rows = ranked_scope(db, "a", [("ds", "q", 'What "ribbon"?', ["first"]),
                                          ("ds", "q2", "???", [])])
            self.assertEqual(rows[0]["fts_ids"], ["first", "second"])
            self.assertEqual(rows[0]["sql_ids"], ["first"])
            self.assertEqual(rows[1]["fts_ids"], [])
            with self.assertRaises(ValueError):
                ranked_scope(db, "a", [("ds", "q", "ribbon", ["foreign"])])
