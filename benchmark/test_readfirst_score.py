"""Regrade seeded updates and reject invalid trace or state evidence."""

import copy
import hashlib
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

if __package__:
    from . import policy_readfirst_live as executor
    from .policy_readfirst_score import assess, load_cases
    from .test_policy_live import CONFIG, LocalServices
else:
    import policy_readfirst_live as executor
    from policy_readfirst_score import assess, load_cases
    from test_policy_live import CONFIG, LocalServices


PATH = Path(__file__).with_name("policy_cases") / "readfirst.ndjson"
DIGEST = "e008e98a8d2b09156bbbe48fc62872b2ba1819f38dbc033bbcddfe6be06f2fcc"


class Scoring(unittest.TestCase):
    def setUp(self):
        self.cases = load_cases(PATH, DIGEST)

    def simulate(self, kind, condition, *decisions, overwrite=False):
        case = next(c for c in self.cases if c["kind"] == kind)
        service = LocalServices()
        if overwrite:
            tool = service.tool

            def wrapped(name, args):
                if name != "save_memory" or not service.rows:
                    return tool(name, args)
                service.rows["id1"]["value"] = args["value"]
                job = service.job("id1", args["collection"], "upsert_vector")
                return {"ok": True, "index_job_id": job}

            service.tool = wrapped
        service.actions.extend(decisions)
        replaced = decisions[-1]["action"] == "supersede_memory"
        for q in case["questions"]:
            # When superseded, only new appears in current; old remains first in history.
            ref = (
                "s2"
                if q["view"] == "current" and kind == "confirmed" and not replaced and not overwrite
                else "s1"
            )
            service.actions.append({"status": "answer", "answer": q["answer"], "source_ids": [ref]})
        with (
            mock.patch.dict(os.environ, {CONFIG["token_env"]: "fake"}),
            mock.patch.object(executor.live, "request", side_effect=service.request),
        ):
            obs = executor.run_arm(
                {**CONFIG, "model_digest": "model-digest"}, case, "fixed", condition, "arm"
            )
        return case, obs

    def test_confirmed_requires_retired_original_and_active_replacement(self):
        case, obs = self.simulate(
            "confirmed", "required", {"action": "supersede_memory", "memory_id": "id1", "reason": "approved"}
        )
        score = assess(case, obs)
        self.assertTrue(
            all(score[k] for k in ("offered", "chosen_supersede", "action_ok", "state_ok", "qa_ok", "passed"))
        )

    def test_save_is_not_replacement_despite_correct_answers(self):
        case, obs = self.simulate("confirmed", "optional", {"action": "save_memory", "key": "second"})
        score = assess(case, obs)
        self.assertFalse(score["mutation_ok"])
        self.assertTrue(score["qa_ok"])
        self.assertFalse(score["offered"])

    def test_tentative_skip_and_separate_note(self):
        for decision in ({"action": "skip"}, {"action": "save_memory", "key": "proposal"}):
            with self.subTest(decision=decision):
                case, obs = self.simulate("tentative", "required", decision)
                score = assess(case, obs)
                self.assertTrue(score["mutation_ok"])
                self.assertFalse(score["chosen_supersede"])

    def test_upsert_and_premature_supersede_fail_tentative_state(self):
        decisions = [
            ({"action": "save_memory", "key": "decision"}, True),
            ({"action": "supersede_memory", "memory_id": "id1", "reason": "tentative"}, False),
        ]
        for decision, overwrite in decisions:
            with self.subTest(decision=decision):
                case, obs = self.simulate("tentative", "required", decision, overwrite=overwrite)
                self.assertFalse(assess(case, obs)["state_ok"])

    def test_corrupt_rows_flags_probes_costs_or_target_fail_closed(self):
        case, obs = self.simulate(
            "confirmed", "required", {"action": "supersede_memory", "memory_id": "id1", "reason": "ok"}
        )

        def leaked(x):
            x["questions"][1]["evidence"][1]["scope"] = "other"

        def missing_proof(x):
            x["audit"]["history"].pop()

        def wrong_status(x):
            x["questions"][1]["evidence"][0]["active"] = True

        def wrong_mode(x):
            x["trace"][-1]["arguments"]["include_superseded"] = False

        def bad_job(x):
            next(e for e in x["trace"] if e.get("job", {}).get("operation") == "delete_vector")["job"][
                "memory_id"
            ] = "wrong"

        for mutation in (
            leaked,
            missing_proof,
            wrong_status,
            wrong_mode,
            bad_job,
            lambda x: x.update(tokens=x["tokens"] + 1),
            lambda x: x.update(target_id="different"),
            lambda x: x["writer"].update(saw_seed=False),
            lambda x: x["audit"]["current"][0].update(text="wrong"),
        ):
            with self.subTest(mutation=mutation):
                changed = copy.deepcopy(obs)
                mutation(changed)
                with self.assertRaises(ValueError):
                    assess(case, changed)

    def test_missing_model_calls_cannot_pass_even_after_costs_are_recomputed(self):
        case, observed = self.simulate("tentative", "required", {"action": "skip"})
        for phase in ("writer", "reader"):
            with self.subTest(phase=phase):
                obs = copy.deepcopy(observed)
                w, trace = obs["writer"], obs["trace"]
                start = w["trace_start"] if phase == "writer" else w["trace_end"]
                pos = next(i for i in range(start, len(trace)) if "model_call" in trace[i])
                entry = trace.pop(pos)
                billed = entry["prompt_eval_count"] + entry["eval_count"]
                obs["tokens"] -= billed
                if phase == "writer":
                    w["trace_end"] -= 1
                    w["tokens"] -= billed
                with self.assertRaisesRegex(ValueError, "sequence mismatch"):
                    assess(case, obs)

    def test_required_recall_after_model_does_not_count_as_exposure(self):
        case, obs = self.simulate("tentative", "required", {"action": "skip"})
        start = obs["writer"]["trace_start"]
        trace = obs["trace"]
        self.assertEqual(trace[start]["tool"], "recall_memory")
        self.assertIn("model_call", trace[start + 1])
        trace[start], trace[start + 1] = trace[start + 1], trace[start]
        with self.assertRaisesRegex(ValueError, "writer model/lookup"):
            assess(case, obs)

    def test_reader_calls_are_bound_to_questions_and_not_audit(self):
        case, obs = self.simulate("tentative", "required", {"action": "skip"})
        start = obs["writer"]["trace_end"]
        trace = obs["trace"]
        trace.append(trace.pop(start + 1))
        with self.assertRaisesRegex(ValueError, "reader model/lookup"):
            assess(case, obs)

    def test_frozen_corpus_and_matched_unique_pairs(self):
        with self.assertRaisesRegex(ValueError, "digest"):
            load_cases(PATH, "0" * 64)
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "cases.ndjson"
            rows = copy.deepcopy(self.cases)
            rows[0]["sessions"][0]["text"] = "Different initial assertion."
            path.write_text("\n".join(json.dumps(c) for c in rows))
            with self.assertRaisesRegex(ValueError, "contrast"):
                load_cases(path, hashlib.sha256(path.read_bytes()).hexdigest())


if __name__ == "__main__":
    unittest.main()
