"""Controls for the paired decision rule and replay boundaries."""

import unittest
from unittest.mock import patch

if __package__:
    from . import policy_readfirst as runner
else:
    import policy_readfirst as runner


class ReadFirstReport(unittest.TestCase):
    def setUp(self):
        self.cases = runner.policy_readfirst_score.load_cases(runner.CASES, runner.CASE_DIGEST)
        self.protocol = {"config": {"model_digest": "frozen"}}
        self.run = {
            "protocol": self.protocol,
            "planned": [c["id"] for c, _ in runner.order(self.cases)],
            "complete": True,
            "preflight": {"model_digest": "frozen"},
            "cases": {},
        }
        for c in self.cases:
            arms = self.run["cases"][c["id"]] = {}
            for arm in runner.ARMS:
                ident = c["id"] + arm
                score = {
                    "offered": arm == "required",
                    "mutation_ok": arm == "required" or c["kind"] == "tentative",
                    "questions": [{"passed": True}] * 2,
                    "scope_ok": True,
                    "action": "skip",
                }
                obs = {
                    "condition": arm,
                    "run_id": ident,
                    "model_digest": "frozen",
                    "collections": {c["scope"]: ident},
                    "writer": {"tokens": 20, "tool_calls": 2},
                    "tokens": 75,
                    "tool_calls": 10,
                    "score": score,
                }
                arms[arm] = {"observed": obs, "assessment": score}
        self.stub = patch.object(runner.policy_readfirst_score, "assess", lambda c, o: o["score"])
        self.stub.start()
        self.addCleanup(self.stub.stop)

    def report(self):
        return runner.summarize(self.run, self.protocol, self.cases)

    def test_mechanism_and_tentative_gate(self):
        self.assertEqual(self.report()["decision"], "validate_on_independent_histories")
        c = next(c for c in self.cases if c["kind"] == "tentative")
        self.run["cases"][c["id"]]["required"]["assessment"]["mutation_ok"] = False
        self.assertEqual(self.report()["decision"], "retain_optional_lookup")

    def test_incomplete_cost_and_missing_exposure(self):
        arm = next(iter(self.run["cases"].values()))["required"]
        arm["assessment"]["offered"] = False
        self.assertEqual(self.report()["decision"], "inconclusive")
        arm["partial"] = arm.pop("observed")
        arm["error"] = "timeout"
        result = self.report()
        self.assertEqual(result["decision"], "inconclusive")
        self.assertEqual(result["arms"]["required"]["incomplete_known_tokens"], 75)

    def test_independent_execution_and_frozen_manifest(self):
        pair = next(iter(self.run["cases"].values()))
        pair["required"]["observed"]["collections"] = pair["optional"]["observed"]["collections"]
        with self.assertRaisesRegex(ValueError, "collection"):
            self.report()
        self.run["protocol"] = {}
        with self.assertRaisesRegex(ValueError, "protocol"):
            self.report()

    def test_arm_order_balanced_by_update_type(self):
        for kind in ("confirmed", "tentative"):
            first = [arms[0] for c, arms in runner.order(self.cases) if c["kind"] == kind]
            self.assertEqual(first.count("required"), 4)


if __name__ == "__main__":
    unittest.main()
