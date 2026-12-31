import unittest

from .evidence_dates import resolve_date
from .public_reader import selection_valid


def query(question, *values, asked="2025-08-12"):
    packet = {"question": question, "question_date": asked,
              "records": [{"key": f"R{i}", "value": val} for i, val in enumerate(values, 1)]}
    reply = resolve_date(packet)
    if reply:
        assert selection_valid(reply, [record["key"] for record in packet["records"]])
    return reply


class EvidenceDateTests(unittest.TestCase):
    def test_anchor_uses_source_date_and_local_event_not_search_rank(self):
        question = "Какого числа прибыл груз для музея?"
        reply = query(question, "2024-03-03\nuser: Вчера прибыл груз для театра.",
                      "2024-03-01\nuser: Вчера прибыл груз для музея.")
        self.assertEqual((reply["answer"], reply["source_keys"]), ("2024-02-29", ["R2"]))
        self.assertEqual(query(question, "2025-01-01\nuser: Вчера прибыл груз для музея.")["answer"], "2024-12-31")

    def test_calendar_day_difference_and_signed_week_offsets(self):
        q = "How many calendar days since the train arrived?"
        for phrase, result in (("two weeks ago", "15"), ("in one day", "0"), ("tomorrow", "0")):
            with self.subTest(phrase=phrase):
                r = query(q, f"2024-02-29\nuser: The train arrived {phrase}.", asked="2024-03-01")
                self.assertEqual(r["answer"], result)
        r = query("Когда прибыл поезд?", "2024-02-28\nuser: Поезд прибыл через одну неделю.")
        self.assertEqual(r["answer"], "2024-03-06")
        r = query("When did the train arrive?", "2024-02-29\nuser: The train arrived 2024-02-20.")
        self.assertEqual(r["answer"], "2024-02-20")

    def test_unrelated_role_ambiguity_and_broken_dates_fail_closed(self):
        q = "On what date did I mail the parcel?"
        cases = [
            ["2025-08-01\nassistant: I mailed the parcel yesterday."],
            ["2025-08-01\nuser: They mailed the parcel yesterday."],
            ["2025-08-01\nuser: I did not mail the parcel yesterday."],
            ["2025-02-29\nuser: I mailed the parcel yesterday."],
            ["2025-08-02\nuser: I mailed the parcel. It was sunny yesterday."],
            ["2025-08-02\nuser: I mailed the parcel and the carrier called yesterday."],
            ["2025-08-02\nuser: I mailed the parcel yesterday or today."],
            ["2025-08-02\nuser: I mailed the parcel today.", "2025-08-04\nuser: I mailed the parcel today."],
            ["2025-09-01\nuser: I mailed the parcel yesterday."],
        ]
        for records in cases:
            with self.subTest(records=records):
                self.assertEqual(query(q, *records)["status"], "unknown")
        self.assertEqual(query("How many days since the race?", "2025-03-01\nuser: The race is today.",
                               asked="")["status"], "unknown")
        self.assertIsNone(query("Which currency is in effect as of the date of my question?"))

    def test_time_of_day_conditionals_and_other_endpoints(self):
        self.assertIsNone(query("When does the shop open?", "2025-08-01\nuser: The shop opens at 09:30."))
        self.assertIsNone(query("When does the shop open?", "2025-08-01\nuser: The shop opens tomorrow at 9am."))
        self.assertIsNone(query("How many days since opening until closure?",
                                "2025-08-01\nuser: Opening and closure were discussed today."))
        self.assertIsNone(query("What day of the week did the fair open?", "2025-08-01\nuser: The fair opened today."))
        self.assertEqual(query("What date does the fair open?",
                               "2025-08-01\nuser: If it rains, the fair opens tomorrow.")["status"], "unknown")


    def test_reversed_actors_and_reported_question_do_not_supply_an_anchor(self):
        for q, text in (("When did Alice visit Bob?", "Bob visited Alice yesterday."),
                        ("Какого числа Алиса навестила Ивана?", "Иван навестил Алису вчера."),
                        ("When did I pay the clinic?", "I asked when the clinic will pay me tomorrow.")):
            with self.subTest(q=q):
                reply = query(q, "2025-08-01\nuser: " + text)
                self.assertTrue(reply is None or reply["status"] == "unknown")
        self.assertEqual(query("When did Alice visit Bob?", "2025-08-01\nuser: Alice visited Bob yesterday.")["answer"],
                         "2025-07-31")

    def test_other_absolute_dates_and_weekdays_delegate(self):
        for phrase in ("on May 4, 2025", "last Friday", "on 04/05/2025"):
            with self.subTest(phrase=phrase):
                self.assertIsNone(query("What date did the gala begin?", f"2025-08-01\nuser: The gala began {phrase}."))
