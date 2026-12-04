"""Check a single-ticket stock import plan using synthetic exported rows."""

from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError, read_export
from plan_stock_lot import OTHER_OPERATIONS, plan


DAY = "2026-11-07"
PURCHASED_AT = DAY + "T00:05:00.123456+03:00"
PRIVATE = "synthetic-private-stock"


def fixture():
    tables = {name: [] for name in OTHER_OPERATIONS}
    tables.update({
        "nutrition_purchases": [{"id": "purchase", "purchased_on": DAY, "store": " Тестовый магазин "}],
        "nutrition_purchase_items": [{
            "id": 1, "purchase_id": "purchase", "name": " " + PRIVATE + " ", "product_id": "catalog",
            "quantity_unit": "г", "quantity": 500.125, "price_rub": 153.27,
        }],
        "nutrition_receipt_keys": [{"purchase_id": "purchase", "receipt_key": "00001:02:03"}],
        "inventory_servings": [{
            "item_id": 1, "consumption_id": "consumption", "finish_lot": 0,
            "basis_json": '{"mode":"amount","unit":"g","amount_min":121,"amount_max":121}',
        }],
        "nutrition_consumptions": [{
            "id": "consumption", "record_id": "meal", "product_id": "catalog", "batch_id": None,
            "occurred_at": DAY + "T10:00:00+03:00",
            "identity_confirmed": 1, "portion_min": 121, "portion_max": 121, "portion_unit": "g",
            "estimates_json": '[{"nutrient_code":"protein","value_min":4.84,"value_max":4.84,"unit":"g"}]',
        }],
        "records": [{"id": "meal", "kind": "meal", "observed_date": DAY, "active": 1}],
        "meal_records": [{
            "record_id": "meal", "food": "Синтетическая порция", "portion": "121 г",
            "calories": None, "protein_g": 4.84, "fat_g": None, "carbs_g": None,
        }],
        "inventory_lot_config": [],
        "nutrition_meal_enrichments": [{"id": "other", "record_id": "outside", "source_kind": "automatic"}],
        "nutrition_products": [{"id": "catalog", "name": PRIVATE}],
        "nutrition_product_identity_history": [{"id": "old-other", "product_id": "outside"}],
        "nutrition_observations": [{"value": 129, "unit": "kcal"}],
    })
    return {"schema_version": 1, "scope": "all", "tables": tables}


def plan_document(document, purchased_at=PURCHASED_AT, *, confirmed_consumed_at=None):
    return plan(read_export(StringIO(json.dumps(document))), purchased_at, confirmed_consumed_at=confirmed_consumed_at)


class StockLotPlanTests(unittest.TestCase):
    def test_exact_single_receipt_and_debit_plan(self):
        report, replay = plan_document(fixture())
        self.assertEqual(report, {
            "schema_version": 1, "scope": "all", "quantity_unit": "g",
            "received_milli": 500125, "debited_milli": 121000, "remaining_milli": 379125,
        })
        self.assertEqual(replay, {
            "receipt": {
                "fiscal_identity": {"fn": "00001", "fd": "02", "fp": "03"},
                "purchased_at": PURCHASED_AT,
                "store_name": "Тестовый магазин",
                "items": [{"name": PRIVATE, "quantity_milli": 500125, "quantity_unit": "g", "line_total_kopecks": 15327}],
            },
            "meal": {"name": "Синтетическая порция", "date": DAY, "grams": 121, "protein_mg_per_100g": 4000},
            "meal_key": "stock-meal-" + sha256(b"meal").hexdigest(),
            "debit": {"quantity_milli": 121000, "quantity_unit": "g"},
        })
        self.assertEqual(plan_document(fixture()), (report, replay))

    def test_confirmed_meal_time_preserves_source_offset_and_calendar_date(self):
        source = fixture()
        occurred_at = DAY + "T01:05:00.654321+03:00"
        source["tables"]["nutrition_consumptions"][0]["occurred_at"] = occurred_at
        report, date_only = plan_document(source)
        timed_report, timed = plan_document(source, confirmed_consumed_at="2026-11-06T22:05:00.654321Z")
        self.assertNotIn("consumed_at", date_only["meal"])
        self.assertEqual(timed_report, report)
        self.assertEqual(timed, {**date_only, "meal": {**date_only["meal"], "consumed_at": occurred_at}})
        self.assertEqual(timed["meal"]["date"], DAY)

    def test_rejects_conflicting_or_inexact_meal_time(self):
        for confirmed, message in (
            (DAY + "T10:00:00.000001+03:00", "расходится с исходным"),
            (DAY + "T10:00:00.0000001+03:00", "микросекунд"),
            (DAY + "T10:00:00", "RFC3339"),
            (DAY + "T10:00:00-00:00", "RFC3339"),
        ):
            with self.subTest(confirmed=confirmed), self.assertRaisesRegex(AuditError, message):
                plan_document(fixture(), confirmed_consumed_at=confirmed)
        source = fixture()
        occurred_at = "2026-11-06T22:05:00.654321Z"
        source["tables"]["nutrition_consumptions"][0]["occurred_at"] = occurred_at
        with self.assertRaisesRegex(AuditError, "Дата записи питания расходится"):
            plan_document(source, confirmed_consumed_at=occurred_at)

    def test_confirmed_time_rejects_structured_estimate_for_the_selected_meal(self):
        source = fixture()
        unconfirmed = plan_document(source)
        occurrence = source["tables"]["nutrition_consumptions"][0]["occurred_at"]
        estimate = {"record_id": "other-meal", "target_date": DAY, "time_hint": "breakfast",
                    "anchor_at": DAY + "T11:00:00+03:00", "original_clock": "10:00"}
        source["tables"]["meal_time_evidence"] = [estimate]
        _, timed = plan_document(source, confirmed_consumed_at=occurrence)
        self.assertEqual(timed["meal"]["consumed_at"], occurrence)
        estimate["record_id"] = "meal"
        with self.assertRaisesRegex(AuditError, "время приёма отмечено как оценочное"):
            plan_document(source, confirmed_consumed_at=occurrence)
        self.assertEqual(plan_document(source), unconfirmed)

    def test_unknown_and_zero_are_distinct_for_price_and_protein(self):
        for amount in (None, 0):
            source = fixture()
            tables = source["tables"]
            tables["nutrition_purchase_items"][0]["price_rub"] = amount
            tables["nutrition_consumptions"][0]["estimates_json"] = "[]"
            tables["meal_records"][0]["protein_g"] = amount
            with self.subTest(amount=amount):
                _, replay = plan_document(source)
                self.assertEqual(replay["receipt"]["items"][0]["line_total_kopecks"], amount)
                self.assertEqual(replay["meal"]["protein_mg_per_100g"], amount)

    def test_rejects_broken_duplicate_and_inactive_links(self):
        for table, field, value in (
            ("nutrition_receipt_keys", "purchase_id", "other"),
            ("nutrition_receipt_keys", "receipt_key", "1:٢:3"),
            ("nutrition_purchase_items", "purchase_id", "other"),
            ("inventory_servings", "item_id", True),
            ("inventory_servings", "consumption_id", "other"),
            ("nutrition_consumptions", "record_id", "other"),
            ("nutrition_consumptions", "product_id", "other"),
            ("meal_records", "record_id", "other"),
            ("records", "observed_date", None),
            ("records", "active", 0),
        ):
            source = fixture()
            source["tables"][table][0][field] = value
            with self.subTest(table=table, field=field), self.assertRaises(AuditError):
                plan_document(source)
        for table in ("nutrition_receipt_keys", "nutrition_purchase_items", "inventory_servings", "nutrition_consumptions"):
            source = fixture()
            rows = source["tables"][table]
            rows.append(rows[0])
            with self.subTest(duplicate=table), self.assertRaises(AuditError):
                plan_document(source)
        source = fixture()
        source["scope"] = "period_with_related_context"
        with self.assertRaises(AuditError):
            plan_document(source)

    def test_rejects_unsupported_stock_operations(self):
        for table in OTHER_OPERATIONS:
            source = fixture()
            source["tables"][table].append({})
            with self.subTest(table=table), self.assertRaises(AuditError):
                plan_document(source)
        for table, fields in (
            ("inventory_servings", {"finish_lot": 1}),
            ("inventory_servings", {"basis_json": '{"mode":"amount","unit":"g","amount_min":121,"amount_max":130}'}),
            ("inventory_servings", {"basis_json": '{"mode":"amount","unit":"g","allowed_lots":["purchase-item:1"]}'}),
            ("nutrition_consumptions", {"batch_id": "batch"}),
            ("nutrition_consumptions", {"portion_max": 122}),
            ("nutrition_purchase_items", {"quantity": 100}),
            ("nutrition_purchase_items", {"quantity_unit": "kg"}),
            ("meal_records", {"portion": "примерно 121 г"}),
        ):
            source = fixture()
            source["tables"][table][0].update(fields)
            with self.subTest(table=table, fields=fields), self.assertRaises(AuditError):
                plan_document(source)
        source = fixture()
        configs = source["tables"]["inventory_lot_config"]
        configs.append({"item_id": 1, "closed_at": "", "product_id": None})
        self.assertEqual(plan_document(source)[0]["remaining_milli"], 379125)
        configs[0]["closed_at"] = PURCHASED_AT
        with self.assertRaises(AuditError):
            plan_document(source)

    def test_effective_product_matches_consumption_and_resolves_one_card(self):
        source = fixture()
        tables = source["tables"]
        tables["inventory_lot_config"].append({"item_id": 1, "closed_at": "", "product_id": "confirmed"})
        tables["nutrition_products"].append({"id": "confirmed"})
        with self.assertRaisesRegex(AuditError, "Подтверждённый товар"):
            plan_document(source)
        tables["nutrition_consumptions"][0]["product_id"] = "confirmed"
        self.assertEqual(plan_document(source)[0]["remaining_milli"], 379125)
        tables["nutrition_products"].pop()
        with self.assertRaisesRegex(AuditError, "сохранённая карточка"):
            plan_document(source)
        tables["nutrition_products"].append({"id": "confirmed"})
        tables["nutrition_product_identity_history"].append({"id": "old", "product_id": "confirmed"})
        with self.assertRaisesRegex(AuditError, "история изменений"):
            plan_document(source)

    def test_rejects_rounded_numbers_known_extra_nutrients_and_relevant_enrichments(self):
        for table, fields in (
            ("nutrition_purchase_items", {"quantity": 500.1251}),
            ("nutrition_purchase_items", {"price_rub": 153.271}),
            ("nutrition_purchase_items", {"quantity": 1e100}),
            ("meal_records", {"protein_g": 4.8401}),
            ("meal_records", {"fat_g": 0}),
            ("nutrition_consumptions", {"estimates_json": '[{"nutrient_code":"calcium","value_min":0,"value_max":0}]'}),
            ("nutrition_consumptions", {"estimates_json": '[{"nutrient_code":"protein","value_min":4.841,"value_max":4.841,"unit":"g"}]'}),
            ("nutrition_consumptions", {"estimates_json": '[{"nutrient_code":"protein","value_min":4.83,"value_max":4.85,"unit":"g"}]'}),
            ("nutrition_meal_enrichments", {"record_id": "meal", "source_kind": "manual"}),
        ):
            source = fixture()
            source["tables"][table][0].update(fields)
            with self.subTest(table=table, fields=fields), self.assertRaises(AuditError):
                plan_document(source)

    def test_requires_confirmed_offset_date_and_chronology(self):
        for timestamp in (None, DAY, DAY + "T08:00:00", DAY + "T08:00:00-00:00", DAY + "T10:00:00+03:00",
                          DAY + "T10:01:00+03:00", DAY + "T00:05:00.1234561+03:00",
                          DAY + "T00:05:00+24:00", "2026-11-06T23:59:00+03:00"):
            with self.subTest(timestamp=timestamp), self.assertRaises(AuditError):
                plan_document(fixture(), timestamp)
        confirmed = DAY + "T04:12:00Z"
        self.assertEqual(plan_document(fixture(), confirmed)[1]["receipt"]["purchased_at"], confirmed)

    def test_rejects_future_purchase_before_a_future_debit(self):
        source = fixture()
        tables = source["tables"]
        future_day = "9998-11-07"
        tables["nutrition_purchases"][0]["purchased_on"] = future_day
        tables["nutrition_consumptions"][0]["occurred_at"] = future_day + "T10:00:00Z"
        tables["records"][0]["observed_date"] = future_day
        with self.assertRaisesRegex(AuditError, "покупки должно быть в прошлом"):
            plan_document(source, future_day + "T09:00:00Z")

    def test_rejects_future_debit_with_a_historical_purchase(self):
        source = fixture()
        tables = source["tables"]
        future_day = "9998-11-07"
        tables["nutrition_consumptions"][0]["occurred_at"] = future_day + "T10:00:00+03:00"
        tables["records"][0]["observed_date"] = future_day
        with self.assertRaisesRegex(AuditError, "исходного расхода должно быть в прошлом"):
            plan_document(source)

    def test_cli_prints_only_the_aggregate_and_never_changes_input(self):
        script = Path(__file__).with_name("plan_stock_lot.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.json"
            encoded = json.dumps(fixture())
            path.write_text(encoded, encoding="utf-8")
            command = [sys.executable, script, path, "--purchased-at", PURCHASED_AT]
            for arguments in ([], ["--confirmed-consumed-at", DAY + "T07:00:00Z"]):
                with self.subTest(arguments=arguments):
                    result = subprocess.run(command + arguments, capture_output=True, text=True, timeout=5)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(json.loads(result.stdout), plan_document(fixture())[0])
                    self.assertNotIn(PRIVATE, result.stdout + result.stderr)
            invalid = subprocess.run(command + ["--confirmed-consumed-at", DAY + "T07:00:01Z"],
                                     capture_output=True, text=True, timeout=5)
            self.assertEqual(invalid.returncode, 1, invalid.stderr)
            self.assertEqual(invalid.stdout, "")
            self.assertIn("расходится с исходным", invalid.stderr)
            self.assertEqual(path.read_text(encoding="utf-8"), encoded)
            self.assertEqual(list(Path(directory).iterdir()), [path])
