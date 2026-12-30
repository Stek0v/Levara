import json
import unittest
from pathlib import Path
from copy import deepcopy

from benchmark import factual_answer_quality as reader
from tools.memory_citations import citation_snapshot, cite_selected


class SelectedCitationsTest(unittest.TestCase):
    def setUp(self):
        self.scope = dict(owner_id='alice', collection='project', room='memory', hall='fact')
        self.note = dict(id='u1', key='policy', value='  4\nмс 🚀  ', owner_id='alice',
                         room='memory', hall='fact', supersession_state='active')
        self.shared = {**self.note, 'id': 'u2', 'key': 'other', 'value': '8 ms', 'owner_id': ''}
        self.answer = dict(status='answer', answer='4 мс', source_keys=['policy'], quotes={'policy': '8 ms'})

    def test_verbatim_selection_uses_prompt_snapshot(self):
        original = deepcopy(self.answer)
        snap = citation_snapshot([self.note, self.shared], **self.scope)
        self.note['value'] = 'updated after recall'
        rendered, refs = cite_selected(self.answer, snap)
        self.assertEqual(rendered, {**original, 'quotes': {'policy': '  4\nмс 🚀  '}})
        self.assertEqual(self.answer, original)
        self.assertEqual([('u1', 'project', 'alice')], [(x['id'], x['collection'], x['owner_id']) for x in refs])

    def test_rejects_wrong_scope_lifecycle_or_record_id(self):
        for change in ({'room': 'ops'}, {'hall': 'event'}, {'collection': 'another'},
                       {'collection_name': 'another'}, {'owner_id': 'bob'}, {'superseded_by': 'u9'},
                       {'valid_until': '2026-01-01'}, {'supersession_state': 'retired'}, {'id': ''}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                citation_snapshot([{**self.note, **change}], **self.scope)
        with self.assertRaises(ValueError):
            citation_snapshot([self.note, self.note], **self.scope)

    def test_ambiguous_keys_and_unavailable_sources_fail_without_partial_output(self):
        for other, keys in (({**self.shared, 'key': 'policy'}, ['policy']),
                            (self.shared, ['policy', 'missing']), (self.shared, ['policy', 'policy'])):
            with self.subTest(keys=keys), self.assertRaises(ValueError):
                cite_selected({**self.answer, 'source_keys': keys}, citation_snapshot([self.note, other], **self.scope))

    def test_unknown_and_conflict(self):
        snap = citation_snapshot([self.note, self.shared], **self.scope)
        unknown = dict(status='unknown', answer=None, source_keys=[])
        conflict = dict(status='conflict', answer=None, source_keys=['other', 'policy'])
        self.assertEqual(cite_selected(unknown, snap), ({**unknown, 'quotes': {}}, []))
        self.assertEqual([r['id'] for r in cite_selected(conflict, snap)[1]], ['u2', 'u1'])
        for answer in ({**unknown, 'source_keys': ['policy']}, {**conflict, 'source_keys': ['other']},
                       {**self.answer, 'source_keys': []}, {**self.answer, 'injected': 1}):
            with self.assertRaises(ValueError):
                cite_selected(answer, snap)

    def test_wrong_source_with_same_text_and_wrong_answer_still_fail_strict_grade(self):
        other = {**self.shared, 'value': self.note['value']}
        ctx = [self.note, other]
        gold = {r['key']: {**r, 'collection': 'project'} for r in ctx}
        case = dict(expected_keys=['policy'], answer_mode='answer', expected_answers=['4 мс'])
        for answer in ({**self.answer, 'source_keys': ['other']}, {**self.answer, 'answer': '8 мс'}):
            out = {}
            reader.grade_selected(out, case, answer, ctx, citation_snapshot(ctx, **self.scope), gold)
            self.assertFalse(out['pass'])

    def test_replay_reads_both_report_formats_and_rejects_changed_evidence(self):
        from tempfile import TemporaryDirectory
        from benchmark.replay_memory_citations import replay

        fixture = {'cases': [dict(id='q', query='latency?', expected_keys=['policy'],
                                  answer_mode='answer', expected_answers=['4 мс'])]}
        with TemporaryDirectory() as directory:
            root = Path(directory)
            fp, gp, qp, rp = [root / (k + '.json') for k in ('fixture', 'gold', 'queries', 'reader')]
            fp.write_text(json.dumps(fixture))
            gp.write_text(json.dumps({'policy': {**self.note, 'collection': 'project'}}))
            qp.write_text(json.dumps(dict(fixture_sha256=reader.digest(fp), owner_id='alice', collection='project',
                                          cases=[dict(case_id='q', query='latency?', results=[self.note])])))
            observed = dict(case_id='q', raw_response=dict(done=True, done_reason='stop',
                                                           message={'content': json.dumps(self.answer)}))
            report = dict(fixture_sha256=reader.digest(fp), gold_sha256=reader.digest(gp),
                          queries_sha256=reader.digest(qp), protocol='ollama', top_k=5, execution_errors=0,
                          planned=1, executed=1, cases=[observed])
            observed.update(reader.grade(fixture['cases'][0], self.answer, [self.note], json.loads(gp.read_text())))
            rp.write_text(json.dumps(report))
            old = replay(qp, fp, rp, 'alice')
            self.assertEqual((old['model_passed'], old['selected_passed']), (0, 1))
            report['citation_mode'] = 'selected'
            observed.update(old['cases'][0])
            rp.write_text(json.dumps(report))
            self.assertEqual(replay(qp, fp, rp, 'alice')['selected_passed'], 1)
            observed['rendered_answer']['quotes']['policy'] = 'changed'
            rp.write_text(json.dumps(report))
            with self.assertRaisesRegex(ValueError, 'could not be reproduced'):
                replay(qp, fp, rp, 'alice')
            qp.write_text(qp.read_text() + ' ')
            with self.assertRaisesRegex(ValueError, 'differ'):
                replay(qp, fp, rp, 'alice')

    def test_frozen_39_question_reader_results(self):
        root = Path(__file__).parent
        fixture_path = root / 'factual_quality_cases.json'
        captures = json.loads((root / 'citation_regression.json').read_text())
        self.assertEqual(reader.digest(fixture_path), captures['fixture_sha256'])
        self.assertEqual(set(captures['runs']), {'sql', 'indexed'})
        for mode, run in captures['runs'].items():
            total = self.replay_run(mode, run, json.loads(fixture_path.read_text()), baseline=True)
            self.assertEqual(total, {'sql': 14, 'indexed': 13}[mode])

    def test_constrained_reader_on_both_frozen_cohorts(self):
        root = Path(__file__).parent
        runs = json.loads((root / 'constrained_reader_regression.json').read_text())
        observed = set()
        for run in runs:
            mode, project = run['mode'], run['project']
            self.assertNotIn((mode, project), observed)
            observed.add((mode, project))
            fixture_path = root / run['cohort']
            self.assertEqual(reader.digest(fixture_path), run['sha256'])
            fixture = json.loads(fixture_path.read_text())
            if project != 'original':
                fixture['cases'] = [c for c in fixture['cases'] if c['project'] == project]
                fixture['facts'] = [f for f in fixture['facts'] if f['project'] == project]
            self.assertEqual(len(run['cases']), 39 if project == 'original' else 13)
            self.replay_run(mode, run, fixture)
        self.assertEqual(observed, {(m, p) for m in ('sql', 'indexed')
                                   for p in ('original', 'prizma', 'sandal', 'veresk', 'zaton')})

    def replay_run(self, mode, run, fixture, baseline=False):
        # Rebuild repeated texts from the hash-locked corpus in captured rank order.
        scope = dict(owner_id=run['owner'], collection=run['collection'])
        facts = {f['key']: f for f in fixture['facts']}
        records = {k: {**facts[k], **scope, 'id': ident, 'supersession_state': 'active'}
                   for k, ident in run['ids'].items()}
        passed = 0
        for case, capture in zip(fixture['cases'], run['cases'], strict=True):
            with self.subTest(mode=mode, case=case['id'], baseline=baseline):
                self.assertEqual(case['id'], capture['id'])
                visible = [records[k] for k in capture['visible']]
                sources = citation_snapshot(visible, **scope, room=case.get('room'), hall=case.get('hall'))
                result = {}
                reader.grade_selected(result, case, capture['reader'], visible, sources, records)
                if baseline:
                    self.assertFalse(result['model_grade']['pass'])
                self.assertEqual(result['pass'], capture['strict'])
                for ref in result['citations']:
                    self.assertEqual(ref['id'], records[ref['key']]['id'])
                    self.assertEqual(ref['quote'], records[ref['key']]['value'])
                passed += result['pass']
        return passed
