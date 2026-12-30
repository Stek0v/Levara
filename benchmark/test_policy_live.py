"""Offline transcript and protocol controls for policy_live."""

import copy
import json
import os
from collections import deque
from unittest import TestCase, main, mock

if __package__:
    from . import policy_live as live
else:
    import policy_live as live


CONFIG = {
    "allow_isolated_writes": True,
    "mcp_url": "http://127.0.0.1:18125",
    "model_url": "http://localhost:11434",
    "model": "small:latest",
    "token_env": "PILOT_TEST_TOKEN",
    "max_tokens": 1000,
    "max_calls": 100,
    "max_seconds": 30,
}
EPISODE = {
    "id": "secret_category",
    "scope": "one",
    "sessions": [
        {"source": "secret_old", "scope": "one", "text": "Первая запись."},
        {"source": "secret_new", "scope": "one", "text": "Вторая запись."},
        {"source": "secret_other", "scope": "two", "text": "Чужая запись."},
    ],
    "questions": [
        {"view": "current", "query": "Что действует?", "answer": "GOLD_SENTINEL"},
        {"view": "history", "query": "Что было раньше?", "answer": "GOLD_SENTINEL"},
    ],
}


class LocalServices:
    def __init__(self):
        self.actions = deque()
        self.requests = []
        self.rows = {}
        self.jobs = []
        self.leak = False

    def request(self, address, method, path, body, headers, deadline):
        self.requests.append((path, copy.deepcopy(body), headers.copy()))
        if path == "/api/tags":
            return {"models": [{"name": "small:latest", "digest": "model-digest"}]}, None
        if path == "/api/v1/auth/me":
            return {"id": "user-1", "is_active": True}, None
        if path == "/api/chat":
            return {
                "model": "small:latest",
                "message": {"content": json.dumps(self.actions.popleft())},
                "done": True,
                "done_reason": "stop",
                "eval_count": 4,
                "prompt_eval_count": 6,
            }, None
        if method == "DELETE" or body.get("method") == "notifications/initialized":
            return {}, None
        rpc = body["method"]
        sid = None
        if rpc == "initialize":
            sid, result = "session", {}
        elif rpc == "tools/list":
            result = {"tools": [{"name": name} for name in live.TOOLS]}
        else:
            args = body["params"]["arguments"]
            payload = self.tool(body["params"]["name"], args)
            result = {"content": [{"text": json.dumps(payload)}]}
        return {"jsonrpc": "2.0", "id": body["id"], "result": result}, sid

    def tool(self, tool, args):
        if tool == "memory_index_status":
            return {"jobs": self.jobs}
        if tool == "recall_memory":
            return {
                "results": [
                    r
                    for r in self.rows.values()
                    if (self.leak or r["collection"] == args["collection"])
                    and (args["include_superseded"] or r["supersession_state"] == "active")
                ]
            }
        if tool == "save_memory":
            collection, value = args["collection"], args["value"]
        elif tool == "supersede_memory":
            old = self.rows[args["old_memory_id"]]
            old["supersession_state"] = "superseded"
            collection, value = old["collection"], args["new_value"]
            self.job(old["id"], collection, "delete_vector")
        else:
            raise AssertionError(tool)
        ident = "id" + str(len(self.rows) + 1)
        self.rows[ident] = {
            "id": ident,
            "owner_id": "user-1",
            "collection": collection,
            "value": value,
            "supersession_state": "active",
        }
        job = self.job(ident, collection, "upsert_vector")
        return {
            "ok": True,
            "index_job_id": job,
            "new_memory_id": ident,
            "old_memory_id": args.get("old_memory_id"),
        }

    def job(self, ident, collection, operation):
        job = "job" + str(len(self.jobs) + 1)
        self.jobs.append(
            {
                "id": job,
                "memory_id": ident,
                "owner_id": "user-1",
                "collection": collection,
                "operation": operation,
                "status": "completed",
            }
        )
        return job


class LiveTest(TestCase):
    def setUp(self):
        env = mock.patch.dict(os.environ, {"PILOT_TEST_TOKEN": "fake-secret"})
        env.start()
        self.addCleanup(env.stop)
        self.services = LocalServices()
        transport = mock.patch.object(live, "request", side_effect=self.services.request)
        transport.start()
        self.addCleanup(transport.stop)

    def test_preflight_executes_scoped_write_and_read(self):
        self.services.actions.append({"ok": True})
        result = live.preflight(CONFIG)
        self.assertTrue(result["round_trip"])
        self.assertEqual(result["model_digest"], "model-digest")
        self.assertTrue(self.services.jobs)
        for path, _, headers in self.services.requests:
            if path in {"/api/tags", "/api/chat"}:
                self.assertNotIn("Authorization", headers)

    def test_choices_execute_and_models_receive_only_visible_inputs(self):
        self.services.actions.extend(
            [
                {"action": "save_memory", "key": "policy"},
                {"action": "recall_memory", "query": "policy"},
                {"action": "supersede_memory", "memory_id": "id1", "reason": "revision"},
                {"action": "save_memory", "key": "other"},
                {"status": "answer", "answer": "2", "source_ids": ["s1"]},
                {"status": "answer", "answer": "1", "source_ids": ["s1"]},
            ]
        )
        arm = live.run_arm(CONFIG, EPISODE, "POLICY VARIANT", "arm")
        self.assertEqual(len(set(arm["collections"].values())), 2)
        self.assertEqual(arm["tokens"], 60)
        self.assertFalse(arm["questions"][1]["evidence"][0]["active"])
        self.assertEqual(arm["questions"][1]["response"]["source_ids"], ["secret_old"])
        self.assertEqual(arm["questions"][0]["response"]["source_ids"], ["secret_new"])
        prompts = [
            json.dumps(b["messages"], ensure_ascii=False)
            for p, b, _ in self.services.requests
            if p == "/api/chat"
        ]
        for prompt in prompts:
            self.assertNotIn("secret_", prompt)
            self.assertNotIn("GOLD_SENTINEL", prompt)
        for reader in prompts[-2:]:
            self.assertNotIn("POLICY VARIANT", reader)
            self.assertNotIn("Чужая запись", reader)
        self.assertNotIn("Первая запись", prompts[1])
        self.assertNotIn("Первая запись", prompts[-2])
        self.assertNotIn("fake-secret", str(arm))

    def test_foreign_retrieval_counts_even_if_reader_abstains(self):
        self.services.leak = True
        self.services.actions.extend(
            [
                {"action": "skip"},
                {"action": "skip"},
                {"action": "save_memory", "key": "x"},
                {"status": "unknown", "answer": None, "source_ids": []},
                {"status": "unknown", "answer": None, "source_ids": []},
            ]
        )
        arm = live.run_arm(CONFIG, EPISODE, "writer policy", "arm")
        self.assertEqual(arm["questions"][0]["evidence"][0]["scope"], "")
        self.assertNotIn("Чужая запись", json.dumps(arm["questions"], ensure_ascii=False))

    def test_unobserved_replacement_denied_before_mutation(self):
        self.services.actions.append(
            {"action": "supersede_memory", "memory_id": "foreign", "reason": "unsafe"}
        )
        with self.assertRaisesRegex(ValueError, "observed"):
            live.run_arm(CONFIG, EPISODE, "policy", "id")
        self.assertFalse(self.services.jobs)

    def test_caps_and_model_digest(self):
        self.services.actions.append({"ok": True})
        with self.assertRaisesRegex(RuntimeError, "token budget"):
            live.preflight({**CONFIG, "max_tokens": 2})
        self.assertFalse(self.services.jobs)
        self.services.actions.append({"ok": True})
        with self.assertRaisesRegex(RuntimeError, "call budget"):
            live.preflight({**CONFIG, "max_calls": 1})
        with self.assertRaisesRegex(RuntimeError, "digest changed"):
            live.run_arm({**CONFIG, "model_digest": "different"}, EPISODE, "policy", "id")

    def test_index_failure_retains_accounting_and_original_error(self):
        def dead_job(ident, collection, operation):
            self.services.jobs.append(
                {
                    "id": "job1",
                    "memory_id": ident,
                    "operation": operation,
                    "collection": collection,
                    "owner_id": "user-1",
                    "status": "dead_letter",
                }
            )
            return "job1"

        with mock.patch.object(self.services, "job", side_effect=dead_job):
            self.services.actions.append({"action": "save_memory", "key": "proposal"})
            with self.assertRaisesRegex(RuntimeError, "dead-letter") as caught:
                live.run_arm(CONFIG, EPISODE, "policy", "bad-index")
        self.assertEqual(caught.exception.partial["tokens"], 10)
        self.assertEqual(caught.exception.partial["tool_calls"], 2)
        self.assertTrue(caught.exception.partial["trace"])

    def test_empty_recall_requires_explicit_result_or_known_message(self):
        rt = live.Runtime(CONFIG)
        rt.connect()
        with mock.patch.object(rt, "call", return_value={"message": "No memories found matching query."}):
            rt.trace.append({})
            self.assertEqual(rt.recall("one", "missing"), [])
        with mock.patch.object(rt, "call", return_value={}):
            with self.assertRaisesRegex(RuntimeError, "malformed"):
                rt.recall("one", "missing")

    def test_truncation_accounts_reported_usage(self):
        def truncated(address, method, path, body, headers, deadline):
            if path == "/api/chat":
                return {"model": CONFIG["model"], "done": True, "done_reason": "length",
                        "prompt_eval_count": 8, "eval_count": 3}, None
            return self.services.request(address, method, path, body, headers, deadline)

        with mock.patch.object(live, "request", side_effect=truncated):
            with self.assertRaisesRegex(RuntimeError, "truncated") as caught:
                live.run_arm(CONFIG, EPISODE, "policy", "truncated")
        partial = caught.exception.partial
        self.assertEqual(partial["tokens"], 11)
        self.assertFalse(partial["unknown_token_usage"])

    def test_second_model_read_timeout_marks_partial_usage(self):
        self.services.actions.append({"action": "skip"})

        def timeout(address, method, path, body, headers, deadline):
            if path == "/api/chat" and not self.services.actions:
                raise TimeoutError("Ollama response read timed out")
            if method == "DELETE":
                raise OSError("cleanup also failed")
            return self.services.request(address, method, path, body, headers, deadline)

        with mock.patch.object(live, "request", side_effect=timeout):
            with self.assertRaisesRegex(TimeoutError, "response read") as caught:
                live.run_arm(CONFIG, EPISODE, "policy", "timeout")
        partial = caught.exception.partial
        self.assertEqual(partial["tokens"], 10)
        self.assertTrue(partial["unknown_token_usage"])
        self.assertEqual(partial["model_calls_without_full_usage"], 1)
        self.assertEqual(partial["trace"][-1]["token_usage"], "unknown")
        self.assertIn("cleanup", str(caught.exception.__notes__))

    def test_index_poll_timeout_retains_attempted_call(self):
        self.services.actions.append({"action": "save_memory", "key": "policy"})

        def timeout(address, method, path, body, headers, deadline):
            if body and body.get("params", {}).get("name") == "memory_index_status":
                raise TimeoutError("index poll read timed out")
            return self.services.request(address, method, path, body, headers, deadline)

        with mock.patch.object(live, "request", side_effect=timeout):
            with self.assertRaisesRegex(TimeoutError, "index poll") as caught:
                live.run_arm(CONFIG, EPISODE, "policy", "index-timeout")
        partial = caught.exception.partial
        self.assertFalse(partial["unknown_token_usage"])
        self.assertEqual(partial["tool_calls"], 2)
        self.assertEqual(partial["trace"][-1]["tool"], "memory_index_status")
        self.assertEqual(partial["trace"][-1]["result"], "unconfirmed")

    def test_cleanup_error_preserves_first_failure(self):
        def faulty(address, method, path, body, headers, deadline):
            if method == "DELETE":
                raise OSError("cleanup")
            return self.services.request(address, method, path, body, headers, deadline)

        with mock.patch.object(live, "request", side_effect=faulty):
            with self.assertRaisesRegex(RuntimeError, "digest changed") as caught:
                live.run_arm({**CONFIG, "model_digest": "changed"}, EPISODE, "policy", "first-error")
        self.assertIn("cleanup", str(caught.exception.__notes__))

    def test_writes_require_disposable_loopback_and_affirmation(self):
        for url in (
            "http://127.0.0.1:8081",
            "https://127.0.0.1:12000",
            "http://user@localhost:1234",
            "http://localhost:1234/path",
            "http://192.0.2.1:1234",
        ):
            with self.subTest(url=url), self.assertRaises(ValueError):
                live.Runtime({**CONFIG, "mcp_url": url})
        with self.assertRaisesRegex(ValueError, "disposable"):
            live.Runtime({**CONFIG, "allow_isolated_writes": False})
        self.assertFalse(self.services.requests)


if __name__ == "__main__":
    main()
