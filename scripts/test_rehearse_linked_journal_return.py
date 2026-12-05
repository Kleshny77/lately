"""Verify journal routing and ordered replay with synthetic inputs."""

from copy import deepcopy
import unittest
from unittest.mock import Mock, call

from audit_prime_meals import AuditError
from plan_portion_return import plan as plan_portion_correction
from rehearse_linked_journal_return import apply_return, plan_correction_from_journal
from rehearse_meal_return_mixed import RehearsalError
from test_audit_portion_return_plan import packet as correction_packet


PURCHASE_KEY = "10000000-0000-4000-8000-000000000001"
DEBIT_KEY = "10000000-0000-4000-8000-000000000002"
LINKED_MEAL_ID = "10000000-0000-4000-8000-000000000003"


def fixture():
    source = correction_packet()
    before = source.pop("before")
    corrected = source.pop("after")["meals"][0]
    linked_meal = {**corrected, "id": LINKED_MEAL_ID, "name": "Вымышленный творог", "revision": 1}
    after = {"cursor": "43", "meals": [corrected, deepcopy(before["meals"][0]), linked_meal]}
    pages = [
        {"cursor": "42", "has_more": True, "changes": [
            {"cursor": "42", "kind": "upsert", "meal_id": corrected["id"], "meal": deepcopy(corrected)},
        ]},
        {"cursor": "43", "has_more": False, "changes": [
            {"cursor": "43", "kind": "upsert", "meal_id": linked_meal["id"], "meal": deepcopy(linked_meal)},
        ]},
    ]
    return before, after, pages, source, deepcopy(linked_meal)


class LinkedJournalPlanTests(unittest.TestCase):
    def test_plans_only_the_ordinary_correction_from_a_complete_two_event_journal(self):
        source = fixture()
        original = deepcopy(source)
        expected = {"operation": "correct_portion", **plan_portion_correction(correction_packet())[1]}
        self.assertEqual(plan_correction_from_journal(*source), expected)
        self.assertEqual(source, original)
        before, after, pages, correction, linked = source
        one_page = {"cursor": "43", "has_more": False, "changes": pages[0]["changes"] + pages[1]["changes"]}
        self.assertEqual(plan_correction_from_journal(before, after, [one_page], correction, linked), expected)

    def test_rejects_missing_foreign_or_reordered_events(self):
        before, after, pages, correction, linked = fixture()
        ordinary, stock = [page["changes"][0] for page in pages]
        foreign = {**stock, "meal_id": PURCHASE_KEY, "meal": {**stock["meal"], "id": PURCHASE_KEY}}
        for changes in ([ordinary], [ordinary, foreign],
                        [{**stock, "cursor": "42"}, {**ordinary, "cursor": "43"}]):
            with self.subTest(changes=changes), self.assertRaises(AuditError):
                plan_correction_from_journal(before, after, [
                    {"cursor": changes[-1]["cursor"], "has_more": False, "changes": changes},
                ], correction, linked)

    def test_checks_the_terminal_page_after_reading_both_events(self):
        before, after, pages, correction, linked = fixture()
        pages[1]["cursor"] = "44"
        with self.assertRaisesRegex(AuditError, "Курсор страницы"):
            plan_correction_from_journal(before, after, pages, correction, linked)

    def test_rejects_wrong_linked_meal_and_unexplained_snapshot_edits(self):
        before, after, pages, correction, linked = fixture()
        with self.assertRaisesRegex(AuditError, "Связанный приём в журнале"):
            plan_correction_from_journal(before, after, pages, correction, {**linked, "grams": 99})
        after["meals"][1]["anything"]["type"] = 1
        with self.assertRaisesRegex(AuditError, "конечным снимком"):
            plan_correction_from_journal(before, after, pages, correction, linked)

    def test_does_not_route_a_stock_linked_correction_as_ordinary(self):
        before, after, pages, correction, linked = fixture()
        correction["stock_after"] = {"status": "completed"}
        with self.assertRaisesRegex(AuditError, "отсутствие складского списания"):
            plan_correction_from_journal(before, after, pages, correction, linked)


class LinkedJournalReplayTests(unittest.TestCase):
    def setUp(self):
        self.command = plan_correction_from_journal(*fixture())
        self.key = self.command["idempotency_key"]
        self.confirmation = {"id": f"record_edit:{self.key}", "created": True}
        self.transport = Mock()
        self.transport.post.return_value = (200, self.confirmation)
        self.transport.purchase.return_value = ("purchase", "item")
        self.transport.debit.return_value = ("consumption", True)

    def apply(self, purchase_key=PURCHASE_KEY, debit_key=DEBIT_KEY):
        return apply_return(self.command, purchase_key, debit_key, self.transport.post,
                            self.transport.purchase, self.transport.debit)

    def test_no_request_for_malformed_command_or_conflicting_key(self):
        for keys in ((PURCHASE_KEY, PURCHASE_KEY), (self.key, DEBIT_KEY), (PURCHASE_KEY, "")):
            with self.subTest(keys=keys), self.assertRaises(RehearsalError):
                self.apply(*keys)
        self.command["body"]["fields"]["protein_g"] = -1
        with self.assertRaises(RehearsalError):
            self.apply()
        self.assertEqual(self.transport.mock_calls, [])

    def test_repeats_identical_correction_after_lost_reply_before_purchase(self):
        sent = []

        def post(path, body, key):
            sent.append((path, deepcopy(body), key))
            body["fields"]["portion"] = "Транспорт изменил копию"
            if len(sent) == 1:
                raise ConnectionError("Ответ потерян после записи")
            return 200, {**self.confirmation, "created": False}

        self.transport.post.side_effect = post
        original = deepcopy(self.command)
        with self.assertRaises(ConnectionError):
            self.apply()
        self.transport.purchase.assert_not_called()
        self.transport.debit.assert_not_called()
        self.assertEqual(self.apply(), (
            {**self.confirmation, "created": False}, ("purchase", "item"), ("consumption", True),
        ))
        self.assertEqual(sent, [("/v2/record/edit", original["body"], self.key)] * 2)
        self.assertEqual(self.command, original)
        self.assertEqual(self.transport.mock_calls[2:], [
            call.purchase(PURCHASE_KEY), call.debit(("purchase", "item"), DEBIT_KEY),
        ])

    def test_rejects_conflict_or_wrong_edit_receipt_before_starting_purchase(self):
        for reply in ((409, {}), (200, {"id": "another-edit", "created": True}),
                      (200, {**self.confirmation, "created": 1})):
            with self.subTest(reply=reply), self.assertRaises(RehearsalError):
                self.transport.post.return_value = reply
                self.apply()
        self.transport.purchase.assert_not_called()
        self.transport.debit.assert_not_called()

    def test_purchase_conflict_stops_before_debit(self):
        self.transport.purchase.side_effect = ValueError("Покупка расходится с записанной")
        with self.assertRaisesRegex(ValueError, "Покупка расходится"):
            self.apply()
        self.assertEqual(self.transport.mock_calls, [
            call.post("/v2/record/edit", self.command["body"], self.key), call.purchase(PURCHASE_KEY),
        ])


if __name__ == "__main__":
    unittest.main()
