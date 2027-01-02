"""Exercise linked purchase return with an in-memory synthetic receiver."""

from copy import deepcopy
import json
import unittest
from unittest.mock import Mock, call
from uuid import UUID

import demo_linked_import as linked
from rehearse_linked_purchase_return import (
    ReturnError,
    plan_return,
    prepare_debit,
    restore_debit,
    restore_purchase,
)


RECEIPT_ID = "c837045a-d6ba-4d06-8fd6-ebb59d64aa15"
LOT_ID = "e14de9ad-50de-4a07-857c-03cf05d621c9"
MEAL_ID = "7ea496db-2987-4c33-b062-65132cf848b3"
TARGET_PRODUCT = "product:8b3626a1-ef36-4ed1-b550-2dd94d64a449"
TARGET_ITEM = 7
OCCURRED_AT = f"{linked.DAY}T10:00:00+03:00"
STOCK_REVISION = "a" * 64
PURCHASE_PATH = "/v2/nutrition/purchases"
DEBIT_PATH = "/v2/nutrition/inventory/consume"
INVENTORY_PATH = "/v2/nutrition/inventory"


def source_chain():
    commands, _ = linked.prepare_plan()
    return {
        "receipt": {**commands["receipt"], "id": RECEIPT_ID, "purchased_at": linked.PURCHASED_AT_UTC},
        "lot": {
            "id": LOT_ID, "receipt_id": RECEIPT_ID, "item_position": 1,
            "received_at": f"{linked.DAY}T07:01:00Z", "quantity_unit": "g",
            "received_quantity_milli": 500125, "remaining_quantity_milli": 379125,
        },
        "meal": {
            **commands["meal"], "id": MEAL_ID, "revision": 1, "protein_mg": 4840,
            "consumed_at": f"{linked.DAY}T07:00:00Z", "recorded_at": f"{linked.DAY}T07:01:00Z",
        },
        "debit": {**commands["debit"], "lot_id": LOT_ID},
    }


class LinkedPurchaseReturnTests(unittest.TestCase):
    def setUp(self):
        self.chain = source_chain()
        self.plan = self.plan_for(self.chain)
        self.purchase_id = f"purchase:{self.plan['purchase_key']}"
        self.receipt_keys = []
        self.item = {
            "id": TARGET_ITEM, "purchase_id": self.purchase_id, "product_id": TARGET_PRODUCT,
            "name": linked.PRODUCT, "quantity": 500.125, "quantity_unit": "г", "price_rub": 153.27,
            "stock_identity": {"status": "linked", "product_id": TARGET_PRODUCT},
        }
        self.inventory_lot = {
            "id": f"purchase-item:{TARGET_ITEM}", "purchase_id": self.purchase_id,
            "purchase_item_id": TARGET_ITEM, "product_id": TARGET_PRODUCT, "unit": "g",
            "quantity_unknown": False, "remaining_min": 500.125, "remaining_max": 500.125,
            "stock_revision": STOCK_REVISION,
        }
        self.destination = Mock(spec_set=["get", "post"])
        self.destination.get.side_effect = self.read_receiver

    def plan_for(self, chain):
        return plan_return(chain, product_id=TARGET_PRODUCT, purchase_day=linked.DAY, occurred_at=OCCURRED_AT)

    def read_receiver(self, path, **params):
        if path == "/v2/operations/export":
            return {"schema_version": 1, "scope": "all", "tables": {"nutrition_receipt_keys": self.receipt_keys}}
        if path == PURCHASE_PATH + "/details":
            self.assertEqual(params, {"purchase_id": self.purchase_id})
            return {
                "id": self.purchase_id, "purchased_on": linked.DAY, "store": "Тестовый магазин",
                "items": [self.item],
            }
        if path == INVENTORY_PATH:
            self.assertEqual(params, {"as_of": OCCURRED_AT, "include_empty": True})
            return {"items": [self.inventory_lot]}
        self.fail(f"Unexpected receiver read: {path}")

    def remember_fiscal_key(self):
        self.receipt_keys.append({"receipt_key": "00001:02:03", "purchase_id": self.purchase_id})

    def test_plan_preserves_local_date_and_exact_receipt_amounts(self):
        purchase = self.plan["purchase"]
        self.assertEqual(purchase["receipt_identity"], {"fn": "00001", "fd": "02", "fp": "03"})
        self.assertEqual(purchase["purchased_on"], linked.DAY)
        item, = purchase["items"]
        self.assertEqual((item["quantity"], item["quantity_unit"], item["price_rub"]), (500.125, "g", 153.27))
        self.assertEqual(item["product_id"], TARGET_PRODUCT)
        self.assertEqual(self.plan, self.plan_for(deepcopy(self.chain)))
        self.assertNotEqual(UUID(self.plan["purchase_key"]), UUID(self.plan["debit_key"]))

    def test_plan_rejects_mismatched_source_links_and_time(self):
        for section, field, value in (
            ("lot", "receipt_id", MEAL_ID),
            ("lot", "item_position", 2),
            ("debit", "lot_id", RECEIPT_ID),
            ("lot", "remaining_quantity_milli", 379124),
            ("meal", "consumed_at", f"{linked.DAY}T07:00:01Z"),
        ):
            with self.subTest(section=section, field=field):
                changed = deepcopy(self.chain)
                changed[section][field] = value
                with self.assertRaises(ReturnError):
                    self.plan_for(changed)

    def test_plan_rejects_meal_time_that_crosses_day_in_receiver_timezone(self):
        self.chain["receipt"]["purchased_at"] = "2000-01-01T10:00:00Z"
        self.chain["meal"]["consumed_at"] = "2000-01-01T19:05:00Z"
        with self.assertRaisesRegex(ReturnError, "Часовой пояс получателя"):
            plan_return(self.chain, product_id=TARGET_PRODUCT, purchase_day="2000-01-01",
                        occurred_at="2000-01-02T00:05:00+05:00")

    def test_lost_purchase_response_reuses_verified_purchase(self):
        def lose_response(*_args):
            self.remember_fiscal_key()
            raise TimeoutError("synthetic response lost after purchase")

        self.destination.post.side_effect = lose_response
        with self.assertRaises(TimeoutError):
            restore_purchase(self.destination, self.plan)

        reloaded_plan = self.plan_for(source_chain())
        self.assertEqual(restore_purchase(self.destination, reloaded_plan), (self.purchase_id, TARGET_ITEM))
        self.destination.post.assert_called_once_with(PURCHASE_PATH, self.plan["purchase"], self.plan["purchase_key"])

    def test_existing_fiscal_key_with_wrong_line_stops_without_writes(self):
        self.remember_fiscal_key()
        self.item["quantity"] = 501.125
        with self.assertRaises(ReturnError):
            restore_purchase(self.destination, self.plan)
        self.destination.post.assert_not_called()

    def test_purchase_response_cannot_authenticate_a_mismatched_fiscal_match(self):
        def report_existing_purchase(*_args):
            self.remember_fiscal_key()
            self.item["price_rub"] = 155
            return 200, {"id": self.purchase_id, "created": False}

        self.destination.post.side_effect = report_existing_purchase
        with self.assertRaises(ReturnError):
            restore_purchase(self.destination, self.plan)
        self.destination.post.assert_called_once_with(PURCHASE_PATH, self.plan["purchase"], self.plan["purchase_key"])

    def test_prepare_debit_rejects_lot_that_does_not_belong_to_purchase(self):
        self.inventory_lot["purchase_id"] = "purchase:wrong-fixture"
        with self.assertRaises(ReturnError):
            prepare_debit(self.destination, self.plan, self.purchase_id, TARGET_ITEM)
        self.destination.post.assert_not_called()

    def test_replay_debit_with_original_revision_and_key_after_lost_response(self):
        self.remember_fiscal_key()
        body = prepare_debit(self.destination, self.plan, self.purchase_id, TARGET_ITEM)
        self.assertEqual(body["lot_id"], f"purchase-item:{TARGET_ITEM}")
        self.assertEqual(body["stock_revision"], STOCK_REVISION)
        self.assertEqual((body["occurred_at"], body["amount_min"], body["amount_max"], body["unit"]),
                         (OCCURRED_AT, 121, 121, "g"))
        checkpoint = json.dumps(body)
        consumption_id = f"stock_serving:{self.plan['debit_key']}"
        self.destination.post.side_effect = [
            TimeoutError("synthetic response lost after debit"),
            (200, {"id": consumption_id, "created": False}),
        ]
        with self.assertRaises(TimeoutError):
            restore_debit(self.destination, self.plan, body)

        self.inventory_lot["stock_revision"] = "b" * 64
        self.assertEqual(restore_debit(self.destination, self.plan, json.loads(checkpoint)), (consumption_id, False))
        self.assertEqual(self.destination.post.call_args_list, [
            call(DEBIT_PATH, json.loads(checkpoint), self.plan["debit_key"]),
            call(DEBIT_PATH, json.loads(checkpoint), self.plan["debit_key"]),
        ])
        inventory_reads = [read for read in self.destination.get.call_args_list if read.args[0] == INVENTORY_PATH]
        self.assertEqual(inventory_reads, [call(INVENTORY_PATH, as_of=OCCURRED_AT, include_empty=True)])

    def test_substituting_a_different_lot_in_the_checkpoint_stops_the_write(self):
        self.remember_fiscal_key()
        body = prepare_debit(self.destination, self.plan, self.purchase_id, TARGET_ITEM)
        with self.assertRaises(ReturnError):
            restore_debit(self.destination, self.plan, {**body, "lot_id": "purchase-item:8"})
        self.destination.post.assert_not_called()


if __name__ == "__main__":
    unittest.main()
