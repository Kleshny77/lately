from contextlib import contextmanager
from dataclasses import replace
from unittest import TestCase
from unittest.mock import Mock, patch

from rehearse_attachment_import import Attachment
from rehearse_unified_import import RehearsalError, rehearse


FIRST_ID = "00000000-0000-4000-8000-000000000001"
SECOND_ID = "00000000-0000-4000-8000-000000000002"
HIDDEN_ID = "00000000-0000-4000-8000-000000000003"


def stock_chain(source_id):
    return {
        "source": {"meal_id": source_id},
        "stock": {"remaining_milli": 179_000},
        "commands": {"receipt": {}, "meal": {"grams": 121}, "debit": {}, "meal_key": source_id},
    }


class SyntheticReceiver:
    def __init__(self, events):
        self.events = events
        self.meals = []
        self.history = None
        self.original = None

    def apply_chain(self, chain, *, prior=None):
        source_id = chain["source"]["meal_id"]
        self.events.append(("apply_chain", source_id, prior is not None))
        identifier = {"first": FIRST_ID, "second": SECOND_ID}[source_id]
        if identifier not in self.meals:
            self.meals.append(identifier)
        return {"meal": {"id": identifier}, "receipt": {"source": source_id}}

    def apply_history(self, history):
        self.events.append(("apply_history", history["source_record_id"]))
        self.history = {"id": HIDDEN_ID, "revision": 3}
        return self.history

    def snapshot(self, results, hidden, history):
        self.events.append(("snapshot", len(results)))
        return {"meal_ids": self.meals, "hidden": self.history}

    def read_original(self, original, target_id):
        self.events.append(("read_original", original.source_id, target_id))
        return self.original

    def store_original(self, original, target_id):
        self.events.append(("store_original", original.source_id, target_id))
        self.original = {"meal_id": target_id, "size": original.size}
        return self.original

    def restart(self):
        self.events.append(("restart",))


class UnifiedImportRehearsalTests(TestCase):
    def setUp(self):
        self.events = []
        self.receiver = SyntheticReceiver(self.events)
        self.plan = {
            "chains": [stock_chain("first"), stock_chain("second")],
            "history": {"source_record_id": "hidden", "revisions": [{"active": True}, {"active": True}, {"active": False}]},
            "original": Attachment("fixture-png", "first", "test.png", "image/png", "c" * 64, 1, b"a"),
        }

    def prepare(self):
        self.events.append(("prepare",))
        return self.plan

    @contextmanager
    def open_receiver(self, plan):
        self.events.append(("open",))
        try:
            yield self.receiver
        finally:
            self.events.append(("close",))

    def test_preparation_failure_never_opens_receiver(self):
        error = ValueError("Bad source fixture")
        open_receiver = Mock()
        with self.assertRaises(ValueError) as raised:
            rehearse(Mock(side_effect=error), open_receiver)
        self.assertIs(raised.exception, error)
        open_receiver.assert_not_called()

    def test_invalid_plan_never_opens_receiver(self):
        changed_original = replace(self.plan["original"], meal_source_id="second")
        bad_plans = (
            {**self.plan, "original": changed_original},
            {**self.plan, "chains": [stock_chain("first"), stock_chain("first")]},
            {**self.plan, "history": {"source_record_id": "hidden", "revisions": [{"active": True}] * 3}},
        )
        for bad_plan in bad_plans:
            with self.subTest(plan=bad_plan):
                open_receiver = Mock()
                with self.assertRaises(RehearsalError):
                    rehearse(lambda: bad_plan, open_receiver)
                open_receiver.assert_not_called()

    def test_reads_checkpoint_before_replaying_then_repeats_complete_plan(self):
        result = rehearse(self.prepare, self.open_receiver)

        initial = ("apply_chain", "first", False)
        replay = ("apply_chain", "first", True)
        history = ("apply_history", "hidden")
        read = ("read_original", "fixture-png", FIRST_ID)
        store = ("store_original", "fixture-png", FIRST_ID)
        self.assertEqual(self.events, [
            ("prepare",), ("open",), initial, history, ("snapshot", 1), read,
            ("restart",), ("snapshot", 1), read, ("prepare",), replay, history, ("snapshot", 1), read,
            ("apply_chain", "second", False), store, read, ("snapshot", 2),
            ("prepare",), replay, history, ("apply_chain", "second", True), store, read, ("snapshot", 2), ("close",),
        ])
        self.assertEqual(result["checkpoint"]["meal_ids"], [FIRST_ID])
        self.assertEqual(result["final"]["meal_ids"], [FIRST_ID, SECOND_ID])
        self.assertEqual(result["original"], {"meal_id": FIRST_ID, "size": 1})

    def test_changed_checkpoint_after_restart_stops_before_replay(self):
        def lose_meal():
            self.receiver.meals.clear()

        with patch.object(self.receiver, "restart", side_effect=lose_meal):
            with self.assertRaisesRegex(RehearsalError, "контрольной точке изменилось"):
                rehearse(self.prepare, self.open_receiver)
        self.assertNotIn(("apply_chain", "first", True), self.events)
        self.assertEqual(self.events[-1], ("close",))

    def test_original_cannot_appear_before_intended_write(self):
        def resurrect_original():
            self.receiver.original = {"meal_id": FIRST_ID, "size": 1}

        with patch.object(self.receiver, "restart", side_effect=resurrect_original):
            with self.assertRaisesRegex(RehearsalError, "Оригинал появился на контрольной точке"):
                rehearse(self.prepare, self.open_receiver)
        self.assertNotIn(("apply_chain", "first", True), self.events)

    def test_changed_plan_after_restart_stops_before_replay(self):
        def prepare_changed_plan():
            plan = self.prepare()
            if self.events.count(("prepare",)) == 2:
                plan["chains"][1]["commands"]["meal"]["grams"] += 1
            return plan

        with self.assertRaisesRegex(RehearsalError, "подготовлен другой общий план"):
            rehearse(prepare_changed_plan, self.open_receiver)
        self.assertNotIn(("apply_chain", "first", True), self.events)

    def test_changed_first_receipt_stops_before_applying_second(self):
        apply_chain = self.receiver.apply_chain

        def change_replay(chain, *, prior=None):
            receipt = apply_chain(chain, prior=prior)
            if prior is not None:
                receipt["meal"]["id"] = SECOND_ID
            return receipt

        with patch.object(self.receiver, "apply_chain", side_effect=change_replay):
            with self.assertRaisesRegex(RehearsalError, "Повтор первой цепочки изменил квитанцию"):
                rehearse(self.prepare, self.open_receiver)
        self.assertNotIn(("apply_chain", "second", False), self.events)

    def test_second_meal_cannot_reuse_hidden_uuid(self):
        apply_chain = self.receiver.apply_chain

        def collide_with_history(chain, *, prior=None):
            receipt = apply_chain(chain, prior=prior)
            if chain["source"]["meal_id"] == "second":
                receipt["meal"]["id"] = HIDDEN_ID
            return receipt

        with patch.object(self.receiver, "apply_chain", side_effect=collide_with_history):
            with self.assertRaisesRegex(RehearsalError, "один UUID"):
                rehearse(self.prepare, self.open_receiver)
        self.assertNotIn(("store_original", "fixture-png", FIRST_ID), self.events)

    def test_changed_original_receipt_fails_complete_replay(self):
        store_original = self.receiver.store_original

        def change_original(_, target_id):
            if self.receiver.original is not None:
                self.receiver.original["meal_id"] = SECOND_ID
                return self.receiver.original
            return store_original(self.plan["original"], target_id)

        with patch.object(self.receiver, "store_original", side_effect=change_original):
            with self.assertRaisesRegex(RehearsalError, "Полный повтор изменил запись оригинала"):
                rehearse(self.prepare, self.open_receiver)
        self.assertEqual(self.events[-1], ("close",))
