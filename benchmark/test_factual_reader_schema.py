import unittest

from benchmark.factual_answer_quality import visible_answer_format


class ReaderSchemaTest(unittest.TestCase):
    def test_status_branches_offer_only_distinct_unambiguous_visible_sources(self):
        for keys, expected in [
            ([], {'unknown': [[]]}),
            (['a', 'a', 'b'], {'unknown': [[]], 'answer': [['b']]}),
            (['b', 'a'], {'unknown': [[]], 'answer': [['b'], ['a'], ['b', 'a']], 'conflict': [['b', 'a']]}),
        ]:
            with self.subTest(keys=keys):
                schema = visible_answer_format([{'key': key} for key in keys])
                found = {}
                for branch in schema['oneOf']:
                    fields = branch['properties']
                    status = fields['status']['const']
                    self.assertEqual(fields['answer']['type'], 'string' if status == 'answer' else 'null')
                    self.assertEqual(fields['quotes'], {'const': {}})
                    found[status] = fields['source_keys']['enum']
                self.assertEqual(found, expected)
        with self.assertRaises(ValueError):
            visible_answer_format([{'key': str(i)} for i in range(6)])
