"""Check the linked rehearsal stops on invalid source or restored state."""

from dataclasses import replace
import unittest
from unittest.mock import Mock, call, patch

import demo
import demo_linked_import as linked


RECEIPT_ID = "c837045a-d6ba-4d06-8fd6-ebb59d64aa15"
LOT_ID = "e14de9ad-50de-4a07-857c-03cf05d621c9"
MEAL_ID = "7ea496db-2987-4c33-b062-65132cf848b3"
TOKEN = "synthetic-session"


class LinkedImportTests(unittest.TestCase):
    def test_invalid_source_link_stops_before_any_http_request(self):
        export = linked.synthetic_export()
        export["tables"]["private_attachments"][0]["target_id"] = "unrelated-source"
        request, restart = Mock(), Mock()
        with patch.object(linked, "synthetic_export", return_value=export):
            with self.assertRaisesRegex(demo.DemoError, "сохранённую запись питания"):
                demo.verify_demo_linked_import(request, "synthetic-key", restart)
        request.assert_not_called()
        restart.assert_not_called()

    def test_changed_balance_stops_replay_before_meal_post(self):
        commands, _ = linked.prepare_plan()
        receipt = {**commands["receipt"], "id": RECEIPT_ID, "purchased_at": linked.PURCHASED_AT_UTC}
        lot = {
            "id": LOT_ID, "receipt_id": RECEIPT_ID, "item_position": 1, "quantity_unit": "g",
            "received_quantity_milli": 500125, "remaining_quantity_milli": 379125,
            "received_at": "2026-11-29T02:00:00Z",
        }
        request = Mock(side_effect=[receipt, {**lot, "remaining_quantity_milli": 500125}])
        with self.assertRaisesRegex(linked.AuditError, "остаток"):
            linked.apply_chain(request, TOKEN, commands, prior={"receipt": receipt, "lot": lot})
        self.assertEqual(request.call_args_list, [
            call("POST", "/v1/receipts", 200, commands["receipt"], TOKEN),
            call("POST", "/v1/inventory/lots", 200, {"receipt_id": RECEIPT_ID, "item_position": 1}, TOKEN),
        ])

    def test_duplicate_meal_in_snapshot_fails_before_attachment(self):
        commands, _ = linked.prepare_plan()
        receipt = {"id": RECEIPT_ID}
        lot = {"id": LOT_ID}
        meal = {**commands["meal"], "id": MEAL_ID, "revision": 1}
        debit = {**commands["debit"], "lot_id": LOT_ID}
        inventory = {
            "status": "calculated", "name": linked.PRODUCT, "quantity_unit": "g",
            "min_quantity_milli": 379125, "max_quantity_milli": 379125, "recipe_available_milli": 379125,
        }
        request = Mock(side_effect=[
            receipt, lot, meal, {"status": "completed", "debit": debit}, inventory,
            {"cursor": "2", "meals": [meal, {**meal, "id": "4809a7af-03d9-4ebd-99af-055b1de6248e"}]},
        ])
        with self.assertRaisesRegex(linked.AuditError, "снимок"):
            linked.verify_destination(request, TOKEN, {"receipt": receipt, "lot": lot, "meal": meal, "debit": debit})
        self.assertEqual(request.call_args, call("GET", "/v1/sync/snapshot", 200, token=TOKEN))

    def test_original_is_rebound_without_changing_source_and_requires_both_checks(self):
        _, attachment = linked.prepare_plan()
        report = {
            "schema_version": 1, "scope": "all", "stored_files": 1, "stored_links": 1, "verified_bytes": 69,
            "idempotent_replay": True, "verified_after_reopen": True,
        }
        with patch.object(linked, "rehearse_original", return_value=report) as rehearse:
            result = linked.verify_original(attachment, MEAL_ID)
        rehearse.assert_called_once_with(replace(attachment, meal_source_id=MEAL_ID))
        self.assertEqual(attachment.meal_source_id, linked.SOURCE_MEAL_ID)
        self.assertEqual((result["verified_original_count"], result["verified_bytes"]), (1, 69))

        with patch.object(linked, "rehearse_original", return_value={**report, "stored_links": 0}):
            with self.assertRaisesRegex(linked.AuditError, "SQLite"):
                linked.verify_original(attachment, MEAL_ID)
