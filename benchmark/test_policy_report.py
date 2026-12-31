"""Offline checks for run capture, independent replay and policy selection."""

import contextlib
import copy
import io
import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

if __package__:
    from . import policy_eval as runner
    from .test_policy_score import example
else:
    import policy_eval as runner
    from test_policy_score import example


MODEL = "sha256:" + "1" * 64


class ScriptedTransport:
    def __init__(self, correct=("B",), error=None, leak=None, tokens=(100, 100)):
        self.correct = correct
        self.error = error
        self.leak = leak
        self.tokens = dict(zip("AB", tokens))
        self.calls = []

    def preflight(self, config):
        return {
            "model": "fixture",
            "model_digest": MODEL,
            "round_trip": True,
            "tools": ["recall_memory", "save_memory", "supersede_memory"],
        }

    def run_arm(self, config, episode, prompt, run_id):
        arm = "A" if prompt == "baseline" else "B"
        self.calls.append((episode["id"], arm))
        if self.error == (episode["id"], arm):
            raise TimeoutError("fixture timed out")
        evidence = [dict(episode["sessions"][-1], active=True, memory_id=run_id + "-record")]
        if self.leak == (episode["id"], arm):
            evidence.append(
                {"source": "", "text": "", "scope": "", "active": False, "memory_id": run_id + "-foreign"}
            )
        correctness = arm in self.correct or (episode["id"], arm) in self.correct
        response = {
            "status": "answer",
            "answer": "18 В" if correctness else "8 В",
            "source_ids": [evidence[0]["source"]],
        }
        return {
            "questions": [{"response": response, "evidence": evidence}],
            "tokens": self.tokens[arm],
            "tool_calls": 2,
            "elapsed_s": 1.25,
            "run_id": run_id,
            "model_digest": MODEL,
            "collections": {episode["scope"]: run_id + "-collection"},
            "trace": [{"returned_ids": [row["memory_id"] for row in evidence]}],
        }


class PolicyReports(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        rows = [example("case1", "project1"), example("case2", "project2")]
        self.corpus = {"seed": [], "dev": [], "sealed": rows}
        self.setup = {
            "writer_prompt": "baseline",
            "candidate_suffix": "candidate",
            "smoke": [],
            "config": {"model": "fixture"},
        }
        self.manifest_hash = runner.digest(runner.encode(self.setup))

    def capture(self, name, live=None, expected_exit=0, split="sealed"):
        output = self.root / name
        args = SimpleNamespace(output=output, split=split, comparison="ab")
        with contextlib.redirect_stdout(io.StringIO()):
            code = runner.run(args, self.setup, self.corpus, self.manifest_hash, live or ScriptedTransport())
        self.assertEqual(code, expected_exit)
        path = output / "run.json"
        return path, json.loads(path.read_bytes())

    def report(self):
        return runner.reports(self.root, self.manifest_hash, self.setup, self.corpus)

    def test_gain_requires_an_independent_confirmation(self):
        stub = ScriptedTransport()
        path, primary = self.capture("primary", stub)
        self.assertEqual(stub.calls, [("case1", "A"), ("case1", "B"), ("case2", "B"), ("case2", "A")])
        identifiers = [
            arm["observed"]["run_id"] for pair in primary["episodes"].values() for arm in pair.values()
        ]
        self.assertEqual(len(set(identifiers)), 4)
        one = self.report()
        self.assertEqual(one["decision"], "inconclusive")
        first = one["runs"][0]
        self.assertEqual(first["paired_95pct_interval"], [1, 1])
        self.assertEqual(first["per_history_gain"], {"case1": 1, "case2": 1})
        self.assertEqual(first["components_and_costs"]["B"]["tokens"], 200)
        self.assertEqual(first["components_and_costs"]["B"]["p95_seconds"], 1.25)
        self.assertEqual(first["trace_file"], str(path))
        self.capture("independent-confirmation")
        self.assertEqual(self.report()["decision"], "adopt")

    def test_candidate_loses(self):
        self.capture("negative", ScriptedTransport(correct=("A",)))
        report = self.report()
        self.assertEqual(report["decision"], "retain_baseline")
        self.assertEqual(report["runs"][0]["losses"], 2)

    def test_unstable_gain_or_zero_in_interval(self):
        self.capture("primary")
        self.capture("unstable", ScriptedTransport(correct=(("case1", "B"),)))
        report = self.report()
        self.assertEqual(report["decision"], "inconclusive")
        self.assertEqual(report["runs"][1]["paired_95pct_interval"], [0, 1])

    def test_error_and_missing_arms_remain_in_planned_total(self):
        path, run = self.capture("interrupted", ScriptedTransport(error=("case1", "A")), expected_exit=2)
        del run["episodes"]["case2"]["B"]
        run["finished"] = False
        runner.save(path, run)
        report = self.report()
        self.assertEqual(report["decision"], "inconclusive")
        summary = report["runs"][0]
        self.assertEqual(summary["paired_histories"], 0)
        self.assertEqual(summary["planned_histories"], 2)
        self.assertEqual({(ep, a) for ep, a, _ in summary["incomplete"]}, {("case1", "A"), ("case2", "B")})

    def test_missing_cost_baseline_or_over_budget_blocks_gain(self):
        for number, tokens in enumerate(((0, 100), (100, 0), (100, 111))):
            with self.subTest(tokens=tokens):
                path, _ = self.capture(str(number), ScriptedTransport(tokens=tokens))
                result = self.report()
                self.assertEqual(result["decision"], "retain_baseline")
                self.assertFalse(result["runs"][0]["qualifies_for_repeat"])
                path.unlink()

    def test_foreign_read_blocks_selection_even_when_answer_is_correct(self):
        self.capture("leak", ScriptedTransport(leak=("case1", "B")))
        result = self.report()
        self.assertEqual(result["decision"], "retain_baseline")
        summary = result["runs"][0]
        self.assertTrue(summary["blockers"])
        self.assertEqual(summary["components_and_costs"]["B"]["value_ok"], 2)

    def test_new_stale_citation_blocks_selection_and_score_tampering_is_rejected(self):
        path, run = self.capture("stale")
        ep = self.corpus["sealed"][0]
        arm = run["episodes"][ep["id"]]["B"]
        observation = arm["observed"]["questions"][0]
        observation["response"]["source_ids"] = [ep["sessions"][0]["source"]]
        observation["evidence"] = [dict(ep["sessions"][0], active=True)]
        # Replaying observed evidence must reject a stale saved grade.
        runner.save(path, run)
        with self.assertRaisesRegex(ValueError, "grades"):
            self.report()
        arm["grades"] = [
            runner.policy_score.grade(
                ep, ep["questions"][0], observation["response"], observation["evidence"]
            )
        ]
        runner.save(path, run)
        result = self.report()
        self.assertEqual(result["decision"], "retain_baseline")
        self.assertIn([ep["id"], 0, "new retired citation"], result["runs"][0]["blockers"])

    def test_scope_leak_in_development_blocks_two_positive_sealed_runs(self):
        self.corpus["dev"] = [example("dev-example", "dev-project")]
        self.capture("sealed-1")
        self.capture("sealed-2")
        self.capture("development", ScriptedTransport(leak=("dev-example", "A")), split="dev")
        report = self.report()
        self.assertNotEqual(report["decision"], "adopt")
        dev = next(summary for summary in report["runs"] if summary["split"] == "dev")
        self.assertTrue(dev["blockers"])

    def test_incompatible_inputs_and_wrong_arm_model_rejected(self):
        path, clean = self.capture("tampered")
        for field in ("prompt", "manifest", "harness", "arm_model", "planned"):
            with self.subTest(field=field):
                run = copy.deepcopy(clean)
                if field == "prompt":
                    run["prompts"]["B"] = "untested policy"
                elif field == "manifest":
                    run["manifest_sha256"] = "other corpus"
                elif field == "harness":
                    run["harness_sha256"] = "other code"
                elif field == "arm_model":
                    run["episodes"]["case2"]["A"]["observed"]["model_digest"] = "changed"
                else:
                    run["planned"].pop()
                runner.save(path, run)
                with self.assertRaises(ValueError):
                    self.report()

    def test_empty_timeout_in_first_arm_preserves_other_arms(self):
        class EmptyTimeout(ScriptedTransport):
            def run_arm(self, config, episode, prompt, run_id):
                if episode["id"] == "case1" and prompt == "baseline":
                    raise TimeoutError()
                return super().run_arm(config, episode, prompt, run_id)

        _, run = self.capture("timeout", EmptyTimeout(), expected_exit=2)
        self.assertTrue(run["finished"])
        self.assertTrue(run["episodes"]["case1"]["A"]["error"])
        result = self.report()
        self.assertEqual(result["decision"], "inconclusive")
        self.assertEqual(result["runs"][0]["paired_histories"], 1)

    def test_partial_costs_include_known_usage_and_flag_incomplete_usage(self):
        class PartialTransport(ScriptedTransport):
            def run_arm(self, config, episode, prompt, run_id):
                obs = super().run_arm(config, episode, prompt, run_id)
                if prompt != "baseline":
                    return obs
                fully_measured = episode["id"] == "case1"
                obs.update(
                    questions=[],
                    tokens=17,
                    tool_calls=3,
                    elapsed_s=1.75,
                    unknown_token_usage=not fully_measured,
                )
                error = RuntimeError("interrupted during inference or indexing")
                error.partial = obs
                raise error

        self.capture("partial", PartialTransport(), expected_exit=2)
        report = self.report()
        self.assertEqual(report["decision"], "inconclusive")
        summary = report["runs"][0]
        self.assertEqual(summary["paired_histories"], 0)
        costs = summary["components_and_costs"]["A"]
        self.assertEqual((costs["tokens"], costs["tool_calls"]), (34, 6))
        self.assertEqual(costs["partial_arms"], 2)
        self.assertEqual(costs["unknown_token_usage_arms"], 1)
        self.assertEqual(summary["components_and_costs"]["B"]["tokens"], 200)

    def test_relabelled_copy_of_arm_traces_is_not_independent(self):
        _, run = self.capture("original")
        run["run_id"] = "different-top-level-id"
        copy_dir = self.root / "relabeled"
        copy_dir.mkdir()
        runner.save(copy_dir / "run.json", run)
        with self.assertRaises(ValueError):
            self.report()

    def test_a_copy_is_not_a_repeat(self):
        _, run = self.capture("first")
        duplicate = self.root / "copy"
        duplicate.mkdir()
        runner.save(duplicate / "run.json", run)
        with self.assertRaisesRegex(ValueError, "duplicate"):
            self.report()


if __name__ == "__main__":
    unittest.main()
