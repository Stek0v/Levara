import logging
import unittest
from unittest.mock import AsyncMock

from benchmark.memory_eval.run_memory_eval import MemoryEvaluator


class PinFixtureTest(unittest.IsolatedAsyncioTestCase):
    async def test_failed_fixture_save_stops_before_wake_up(self):
        evaluator = MemoryEvaluator("http://unused", "test", logging.getLogger(__name__))
        evaluator._call = AsyncMock(side_effect=[
            ({"structuredContent": {"ok": True}}, 1),
            ({"error": {"message": "fixture write failed"}}, 1),
        ])
        result = await evaluator.cat11_context_efficiency({})
        self.assertEqual((result.score, result.failed), (0, 1))
        self.assertEqual([s.step for s in evaluator.report.steps], ["save_pin_fixture"])
        self.assertIn("pin_1", evaluator.report.steps[0].meta["detail"])
        self.assertEqual(evaluator._call.await_count, 2)
