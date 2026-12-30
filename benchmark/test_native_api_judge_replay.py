import json
import unittest

from .native_api_judge_replay import Replay


class FrozenDraftTest(unittest.TestCase):
    def test_reader_bytes_bound_to_identical_question_and_checker_input(self):
        qs = [{"id": "q", "text": "Which rate?"}, {"id": "other-owner", "text": "Which rate?"}]
        draft = b' { "choices": [{"message": {"content": "invalid JSON draft"}}] }\n'
        source = {"model": "reader", "messages": [{"content": "context\n\nQuestion: Which rate?"}],
                  "response_format": {"json_schema": {"name": "rag_answer"}}}
        raw = json.dumps(source).encode()
        inputs = {}
        capture = Replay(qs, inputs, {}, "reader", "other", "reader")
        self.assertEqual(capture.dispatch(raw, lambda *_: (200, draft)), (200, draft))

        other_raw = raw.replace(b"context", b"other owner's context")
        capture.dispatch(other_raw, lambda *_: (200, b'{"choices": []}'))
        self.assertEqual(list(inputs), ["q", "other-owner"])

        current = Replay(qs, inputs, {}, "reader", "other", "current")
        independent = Replay(qs, inputs, current.reviews, "reader", "other", "independent")
        check = {**source, "messages": [{"content": json.dumps({"question": "Which rate?", "draft_claims": []})}],
                 "response_format": {"json_schema": {"name": "rag_property_review"}}}
        check_raw = json.dumps(check).encode()
        for replay in (current, independent):
            self.assertEqual(replay.dispatch(raw, lambda *_: self.fail("reader regenerated")), (200, draft))
            def judge(request, alternate):
                expected_bytes = check_raw.replace(b'"model": "reader"', b'"model": "other"') if alternate else check_raw
                self.assertEqual(request, expected_bytes)
                actual = json.loads(request)
                self.assertEqual(actual.pop("model"), "other" if alternate else "reader")
                self.assertEqual(actual, {k: v for k, v in check.items() if k != "model"})
                return 200, b'{}'
            replay.dispatch(check_raw, judge)
            self.assertEqual(replay.dispatch(other_raw, lambda *_: self.fail()), (200, b'{"choices": []}'))

        changed = Replay(qs, inputs, current.reviews, "reader", "other", "independent")
        with self.assertRaisesRegex(ValueError, "reader request changed"):
            changed.dispatch(raw.replace(b"context", b"changed context"), lambda *_: self.fail())
        with self.assertRaisesRegex(ValueError, "verifier request changed"):
            changed.dispatch(check_raw.replace(b"draft_claims", b"other_claims"), lambda *_: self.fail())
