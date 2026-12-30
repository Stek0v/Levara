#!/usr/bin/env python3
"""Paired comparison on a complete frozen Ollama reader run with no new model calls."""
import argparse
import json
from collections import Counter
from pathlib import Path

if __package__:
    from . import factual_answer_quality as reader
else:
    import factual_answer_quality as reader


def replay(queries_path, fixture_path, reader_path, owner_id):
    gold_path = queries_path.with_name('gold.json')
    original, queries, fixture, gold = (json.loads(p.read_text()) for p in
                                        (reader_path, queries_path, fixture_path, gold_path))
    digests = {k: reader.digest(p) for k, p in (
        ('fixture_sha256', fixture_path), ('gold_sha256', gold_path), ('queries_sha256', queries_path))}
    if (any(original.get(k) != v for k, v in digests.items()) or queries['fixture_sha256'] != digests['fixture_sha256']
            or original['protocol'] != 'ollama' or original['top_k'] != 5 or original['execution_errors']
            or queries.get('owner_id', owner_id) != owner_id):
        raise ValueError('reader, inputs or owner differ from capture')
    ids = [c['id'] for c in fixture['cases']]
    if (len(set(ids)) != len(ids) or len(ids) != original['executed'] or len(ids) != original['planned']
            or any([r['case_id'] for r in report['cases']] != ids for report in (original, queries))):
        raise ValueError('incomplete or mismatched case sequence')
    counts = Counter()
    rows = []
    for case, retrieved, observed in zip(fixture['cases'], queries['cases'], original['cases']):
        body = observed['raw_response']
        if (not body.get('done') or body.get('done_reason') == 'length' or observed.get('error')
                or retrieved['query'] != case['query'] or retrieved.get('status') == 'error'):
            raise ValueError('incomplete or mismatched question or model output')
        context = retrieved['results'][:5]
        sources = reader.citation_snapshot(context, owner_id=owner_id, collection=queries['collection'],
                                           room=case.get('room'), hall=case.get('hall'))
        answer = reader.parse_reader_answer(body['message']['content'])
        result = {'case_id': case['id'], 'selection': answer}
        reader.grade_selected(result, case, answer, context, sources, gold)
        before = result['model_grade']
        raw_grade = observed
        if original.get('citation_mode') == 'selected':
            raw_grade = observed['model_grade']
            if any(result[k] != observed[k] for k in ('pass', 'citations', 'rendered_answer', 'errors')):
                raise ValueError('recorded selected citations or strict grade could not be reproduced')
        if any(before[k] != raw_grade[k] for k in ('pass', 'exact_answer', 'citations_correct', 'decision_correct')):
            raise ValueError('original strict grade could not be reproduced')
        counts['model_passed'] += before['pass']
        counts['selected_passed'] += result['pass']
        counts['model_citations_correct'] += before['citations_correct']
        counts['selected_citations_correct'] += result['citations_correct']
        counts['invalid_selections'] += 'citation_error' in result
        rows.append(result)
    return {**digests, 'reader_sha256': reader.digest(reader_path), 'owner_id': owner_id,
            'questions': len(rows), **counts, 'cases': rows}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--queries', type=Path, required=True)
    parser.add_argument('--reader', type=Path, required=True)
    parser.add_argument('--owner-id', required=True)
    parser.add_argument('--fixture', type=Path, default=Path(__file__).with_name('factual_quality_cases.json'))
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    result = replay(args.queries, args.fixture, args.reader, args.owner_id)
    with args.output.open('x') as out:
        json.dump(result, out, ensure_ascii=False, indent=2)
    print(json.dumps({k: v for k, v in result.items() if isinstance(v, int)}))
