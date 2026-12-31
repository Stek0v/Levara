import copy
import json
import unittest

from .dialogue_dev_scores import date_error, fingerprint, score, summarize


def case(expected, answer, status="answer", keys=("R1",), variant="a"):
    g = dict(id="sample", variant=variant, pair="p", family=6, status=expected,
             answers=["2024-02-29"] if expected == "answer" else [],
             evidence=["scoped"] if expected != "unknown" else [])
    m = dict(key="scoped", date="2024-03-01", role="user", text="yesterday")
    v = dict(id="sample", question="Which day?", question_date="2024-05-01", messages=[m])
    packet = dict(question=v["question"], question_date=v["question_date"],
                  records=[dict(key="R1", value="2024-03-01\nuser: yesterday")])
    bundle = dict(id="sample", packet=packet, message_ids=["scoped"])
    reply = dict(status=status, answer=answer, source_keys=list(keys), quotes={})
    r = dict(id="sample", context_sha256=fingerprint(packet), raw=json.dumps(reply), reply=reply,
             valid=True, stop="stop")
    if expected != "answer":
        g["family"] = 9
    return g, v, bundle, r


class DevScorer(unittest.TestCase):
    def test_calendar_equivalence_is_strict_about_whole_answer_and_day(self):
        for text in ("2024-02-29", "29.02.2024", "29 февраля 2024 года", "February 29, 2024"):
            self.assertEqual(date_error("2024-02-29", text), 0)
        self.assertEqual(date_error("2024-02-29", "March 1, 2024"), 1)
        for text in ("2024-02-30", "02/03/2024", "2024-02-29 or 2024-03-01", "R2", None):
            self.assertIsNone(date_error("2024-02-29", text))
        self.assertEqual(date_error("11", "10 days."), -1)
        self.assertEqual(date_error("11", "11 дней"), 0)
        self.assertIsNone(date_error("11", "10 or 11 days"))

    def test_refusal_and_format_and_evidence(self):
        r = score(*case("answer", "February 29, 2024"))
        self.assertEqual(r["date_delta_days"], 0)
        self.assertFalse(r["strict"])
        good = score(*case("answer", "2024-02-29"))
        refused = score(*case("unknown", None, "unknown", [], "b"))
        false_refusal = score(*case("answer", None, "unknown", []))
        guess = score(*case("unknown", "a"))
        summary = summarize([good, refused, false_refusal, guess])
        self.assertEqual((summary["strict"], summary["refusal"]["false_on_answer"]), (2, 1))
        self.assertEqual((summary["refusal"]["precision"], summary["refusal"]["recall"]), (.5, .5))
        self.assertEqual(summarize([good])["refusal"]["precision"], None)
        self.assertEqual(summarize([good, refused])["pairs_strict"], 1)

    def test_receipt_must_match_visible_sources_and_raw_reply(self):
        g, v, b, r = case("answer", "2024-02-29")
        bad = copy.deepcopy(b)
        bad["message_ids"] = ["not-visible"]
        with self.assertRaisesRegex(ValueError, "scoped"):
            score(g, v, bad, r)
        bad = copy.deepcopy(b)
        bad["packet"]["records"][0]["value"] += " extra"
        with self.assertRaisesRegex(ValueError, "scoped"):
            score(g, v, bad, {**r, "context_sha256": fingerprint(bad["packet"])})
        with self.assertRaisesRegex(ValueError, "raw"):
            score(g, v, b, {**r, "raw": "null"})
        r["reply"]["source_keys"] = ["R7"]
        r.update(raw=json.dumps(r["reply"]), valid=False)
        bad_selection = score(g, v, b, r)
        self.assertEqual(bad_selection["out_of_packet_refs"], ["R7"])
        self.assertFalse(bad_selection["strict"])
