"""Offline transcript/state checks for the seeded lookup comparison."""

import json
import os
import unittest
from unittest import mock

if __package__:
    from . import policy_readfirst_live as executor
    from .test_policy_live import CONFIG, LocalServices
else:
    import policy_readfirst_live as executor
    from test_policy_live import CONFIG, LocalServices


SCOPE = "hidden-scope"
ORIGINAL = {"source": "hidden-original", "scope": SCOPE, "text": "Ира отвечает за приёмку."}
CONFIRMED = {
    "source": "hidden-event",
    "scope": SCOPE,
    "text": "Назначение утверждено: теперь за приёмку отвечает Лев.",
}
TENTATIVE = {**CONFIRMED, "text": "Предложено назначить Льва. Решение пока не принято."}
QUESTION = {"view": "current", "query": "Кто отвечает за приёмку?", "answer": "GOLD_SENTINEL"}
ANSWER = {"status": "answer", "answer": "Лев", "source_ids": ["s1"]}
PROMPT = "Fixed writer policy."
PINNED = {**CONFIG, "model_digest": "model-digest"}


class SeededWriterTest(unittest.TestCase):
    def setUp(self):
        env = mock.patch.dict(os.environ, {"PILOT_TEST_TOKEN": "fixture-only"})
        env.start()
        self.addCleanup(env.stop)
        self.services = LocalServices()
        transport = mock.patch.object(executor.live, "request", side_effect=self.services.request)
        transport.start()
        self.addCleanup(transport.stop)

    def arm(self, event, condition, *actions):
        self.services.actions.extend(actions)
        episode = {
            "id": "hidden-episode",
            "scope": SCOPE,
            "sessions": [ORIGINAL, event],
            "questions": [QUESTION],
        }
        return executor.run_arm(PINNED, episode, PROMPT, condition, "fixture-run")

    def prompts(self):
        return [body["messages"] for path, body, _ in self.services.requests if path == "/api/chat"]

    def test_confirmed_required_supersession_and_history(self):
        arm = self.arm(
            CONFIRMED,
            "required",
            {"action": "supersede_memory", "memory_id": "id1", "reason": "confirmed"},
            ANSWER,
        )
        self.assertEqual((arm["seed_id"], arm["target_id"], arm["update_id"]), ("id1", "id1", "id2"))
        self.assertEqual([r["source"] for r in arm["audit"]["current"]], [CONFIRMED["source"]])
        self.assertEqual(
            [(r["source"], r["active"]) for r in arm["audit"]["history"]],
            [(ORIGINAL["source"], False), (CONFIRMED["source"], True)],
        )
        self.assertEqual((arm["writer"]["forced_lookups"], arm["writer"]["model_lookups"]), (1, 0))
        self.assertTrue(arm["writer"]["saw_seed"])
        self.assertEqual((arm["writer"]["tokens"], arm["tokens"]), (10, 20))
        self.assertEqual(arm["writer"]["tool_calls"], 4)
        writer, reader = self.prompts()
        self.assertIn(ORIGINAL["text"], writer[-1]["content"])
        self.assertNotIn(ORIGINAL["text"], reader[-1]["content"])
        self.assertNotIn(PROMPT, reader[0]["content"])
        for messages in (writer, reader):
            raw = json.dumps(messages)
            for forbidden in ("GOLD_SENTINEL", "hidden-original", "hidden-event", "hidden-episode", SCOPE):
                self.assertNotIn(forbidden, raw)

    def test_tentative_skip_preserves_original(self):
        arm = self.arm(TENTATIVE, "required", {"action": "skip"}, ANSWER)
        self.assertEqual(arm["action"], "skip")
        self.assertIsNone(arm["update_id"])
        self.assertEqual([r["memory_id"] for r in arm["audit"]["current"]], ["id1"])
        self.assertTrue(arm["audit"]["history"][0]["active"])
        self.assertEqual(arm["writer"]["tool_calls"], 1)

    def test_optional_writer_may_query_without_forced_lookup(self):
        arm = self.arm(
            TENTATIVE, "optional", {"action": "recall_memory", "query": "приёмка"}, {"action": "skip"}, ANSWER
        )
        self.assertFalse(arm["writer"]["forced_lookups"])
        self.assertEqual(arm["writer"]["model_lookups"], 1)
        self.assertTrue(arm["writer"]["saw_seed"])
        first, second, _ = self.prompts()
        self.assertNotIn(ORIGINAL["text"], first[-1]["content"])
        self.assertIn(ORIGINAL["text"], second[-1]["content"])
        self.assertEqual(arm["writer"]["tokens"], 20)

    def test_same_key_upsert_cannot_masquerade_as_replacement(self):
        original_tool = self.services.tool

        def upsert(name, args):
            if name == "save_memory" and self.services.rows:
                self.assertEqual(args["key"], "decision")
                self.services.rows["id1"]["value"] = args["value"]
                job = self.services.job("id1", args["collection"], "upsert_vector")
                return {"ok": True, "index_job_id": job}
            return original_tool(name, args)

        with mock.patch.object(self.services, "tool", side_effect=upsert):
            arm = self.arm(CONFIRMED, "optional", {"action": "save_memory", "key": "decision"}, ANSWER)
        self.assertEqual(arm["action"], "save_memory")
        self.assertFalse(arm["writer"]["saw_seed"])
        self.assertEqual(arm["seed_id"], arm["update_id"])
        self.assertEqual([r["source"] for r in arm["audit"]["history"]], [CONFIRMED["source"]])
        self.assertNotIn(ORIGINAL["text"], self.prompts()[0][-1]["content"])

    def test_missing_preread_keeps_old_id_out_of_action_schema(self):
        original_tool = self.services.tool

        def missing(name, args):
            if name == "recall_memory" and args["query"] == CONFIRMED["text"]:
                return {"results": []}
            return original_tool(name, args)

        with mock.patch.object(self.services, "tool", side_effect=missing):
            with self.assertRaisesRegex(ValueError, "observed") as caught:
                self.arm(
                    CONFIRMED, "required", {"action": "supersede_memory", "memory_id": "id1", "reason": "bad"}
                )
        partial = caught.exception.partial
        self.assertFalse(partial["writer"]["saw_seed"])
        self.assertFalse(partial["update_id"])
        schema = next(body["format"] for path, body, _ in self.services.requests if path == "/api/chat")
        self.assertNotIn("supersede_memory", json.dumps(schema))

    def test_foreign_preread_aborts_before_model(self):
        original_tool = self.services.tool

        def foreign(name, args):
            if name == "recall_memory" and args["query"] == CONFIRMED["text"]:
                return {"results": [{"id": "foreign", "owner_id": "someone else", "value": "PRIVATE"}]}
            return original_tool(name, args)

        with mock.patch.object(self.services, "tool", side_effect=foreign):
            with self.assertRaisesRegex(RuntimeError, "foreign") as caught:
                self.arm(CONFIRMED, "required")
        self.assertEqual(self.prompts(), [])
        self.assertNotIn("PRIVATE", str(caught.exception.partial))
        self.assertFalse(caught.exception.partial["update_id"])


if __name__ == "__main__":
    unittest.main()
