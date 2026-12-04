"""Check both stock chains together before preparing their REST payloads."""

from copy import deepcopy
from hashlib import sha256
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from audit_prime_meals import AuditError
import plan_stock_batch_import as batch


class StockBatchPlanTests(unittest.TestCase):
    def assert_preflight_rejects(self, export, times, message):
        with patch.object(batch, "plan_single_lot") as single_plan:
            with self.assertRaisesRegex(AuditError, message):
                batch.plan(export, times)
            single_plan.assert_not_called()

    def test_orders_two_same_name_receipts_and_preserves_distinct_pack_sizes(self):
        export, times = batch.synthetic_fixture()
        original = deepcopy(export)
        report, chains = batch.plan(export, times)
        self.assertEqual(export, original)
        self.assertEqual(report, {
            "schema_version": 1, "scope": "all", "quantity_unit": "g", "planned_chains": 2,
            "received_milli": 600000, "debited_milli": 302000, "remaining_milli": 298000,
        })
        for chain, position, fd, size, grams, protein_mg in zip(
            chains, (1, 2), ("41", "42"), (150, 300), (121, 181), (4840, 7240),
        ):
            source, commands, stock = chain["source"], chain["commands"], chain["stock"]
            self.assertEqual(source, {"purchase_id": f"synthetic-purchase-{fd}", "item_id": position,
                                      "consumption_id": f"synthetic-consumption-{fd}",
                                      "meal_id": f"synthetic-meal-{fd}", "product_id": f"synthetic-product-{size}"})
            receipt = commands["receipt"]
            self.assertEqual(receipt["fiscal_identity"], {"fn": "00001", "fd": fd, "fp": "00003"})
            self.assertEqual(receipt["purchased_at"], times[source["purchase_id"]])
            self.assertEqual(receipt["items"], [{
                "name": "Тестовый творог", "quantity_milli": 300000, "quantity_unit": "g", "line_total_kopecks": 10000,
                "identity": {"variant": {"brand": "Вымышленная марка", "name": "Тестовый творог",
                                         "package_quantity_milli": size * 1000, "package_unit": "g"}},
            }])
            self.assertEqual(stock["remaining_milli"], (300 - grams) * 1000)
            self.assertEqual(commands["debit"], {"quantity_milli": grams * 1000, "quantity_unit": "g"})
            self.assertEqual(commands["meal"]["date"], "2000-01-02")
            self.assertEqual(commands["meal"]["grams"], grams)
            self.assertEqual((grams * commands["meal"]["protein_mg_per_100g"] + 50) // 100, protein_mg)
            self.assertEqual(commands["meal_key"], "stock-meal-" + sha256(source["meal_id"].encode()).hexdigest())
        for rows in export["tables"].values():
            rows.reverse()
        self.assertEqual(batch.plan(export, dict(reversed(list(times.items())))), (report, chains))

    def test_checks_duplicate_keys_and_coverage_before_partition(self):
        for table, field in (
            ("nutrition_receipt_keys", "receipt_key"), ("nutrition_receipt_keys", "purchase_id"),
            ("nutrition_purchase_items", "id"), ("inventory_lot_config", "item_id"),
            ("inventory_servings", "consumption_id"), ("nutrition_consumptions", "record_id"),
        ):
            export, times = batch.synthetic_fixture()
            first, second = export["tables"][table]
            second[field] = first[field]
            with self.subTest(table=table, field=field):
                self.assert_preflight_rejects(export, times, "повторяется")

        for table, field, orphan_id in (
            ("nutrition_products", "id", "orphan-product"), ("inventory_lot_config", "item_id", 20),
            ("nutrition_purchase_item_originals", "item_id", 20),
        ):
            export, times = batch.synthetic_fixture()
            rows = export["tables"][table]
            rows.append({**rows[0], field: orphan_id})
            with self.subTest(table=table):
                self.assert_preflight_rejects(export, times, "лишних строк|отсутствующую позицию")

        export, times = batch.synthetic_fixture()
        first, second = export["tables"]["inventory_servings"]
        first["consumption_id"], second["consumption_id"] = second["consumption_id"], first["consumption_id"]
        self.assert_preflight_rejects(export, times, "товар другой цепочки")
        export, times = batch.synthetic_fixture()
        export["tables"]["records"].append({"id": "unrelated-journal", "kind": "journal"})
        self.assert_preflight_rejects(export, times, "лишних строк")

    def test_rejects_missing_time_and_unproven_pack_size(self):
        export, times = batch.synthetic_fixture()
        times.pop("synthetic-purchase-42")
        self.assert_preflight_rejects(export, times, "подтверждённое время")
        export, times = batch.synthetic_fixture()
        times["synthetic-purchase-42"] = "2000-01-02T03:00:00"
        self.assert_preflight_rejects(export, times, "RFC3339")

        for field, value, message in (
            ("package_size", None, "Масса упаковки"), ("package_unit", "ml", "нужны граммы"),
            ("product_id", "synthetic-product-150", "другой товар"),
            ("closed_at", "2000-01-02T23:00:00+03:00", "закрытую партию"),
        ):
            export, times = batch.synthetic_fixture()
            export["tables"]["inventory_lot_config"][1][field] = value
            with self.subTest(field=field):
                self.assert_preflight_rejects(export, times, message)

    def test_rejects_ambiguous_evidence_or_operations_before_partition(self):
        for field, value in (("gtin", "4601234567893"), ("variant", "Черничный")):
            export, times = batch.synthetic_fixture()
            export["tables"]["nutrition_products"][1][field] = value
            with self.subTest(field=field):
                self.assert_preflight_rejects(export, times, "GTIN или отдельное описание варианта")

        for table in ("inventory_lot_history", "inventory_piece_basis", "inventory_edible_basis",
                      "nutrition_product_identity_history", "inventory_receipt_barcodes", "record_revisions"):
            export, times = batch.synthetic_fixture()
            export["tables"][table] = [{"item_id": 2}]
            with self.subTest(table=table):
                self.assert_preflight_rejects(export, times, "операции или история|неподдерживаемые таблицы")

        export, times = batch.synthetic_fixture()
        agreed = batch.plan(export, times)
        export["tables"]["unhandled_source_table"] = []
        self.assertEqual(batch.plan(export, times), agreed)
        export["tables"]["unhandled_source_table"].append({"item_id": 2})
        self.assert_preflight_rejects(export, times, "неподдерживаемые таблицы")
        export, times = batch.synthetic_fixture()
        export["attachments"] = [{"target_id": "synthetic-purchase-42"}]
        self.assert_preflight_rejects(export, times, "вложений нужно перенести отдельно")

        for field, value, message in (("package_size", 150, "Фасовка расходится"),
                                      ("quantity", 301, "Масса или цена расходится"),
                                      ("identity_at_import", None, "подтверждением в исходной строке")):
            export, times = batch.synthetic_fixture()
            row = export["tables"]["nutrition_purchase_item_originals"][1]
            saved = json.loads(row["original_json"])
            row["original_json"] = json.dumps({**saved, field: value})
            with self.subTest(field=field):
                self.assert_preflight_rejects(export, times, message)

        export, times = batch.synthetic_fixture()
        del export["tables"]["nutrition_purchase_item_originals"]
        export["tables"]["inventory_lot_config"][1]["package_size"] = 150
        self.assert_preflight_rejects(export, times, "совпадают по марке, названию и фасовке")

    def test_cli_prints_only_aggregates_and_does_not_change_inputs(self):
        export, times = batch.synthetic_fixture()
        report, _ = batch.plan(export, times)
        script = Path(__file__).with_name("plan_stock_batch_import.py")
        with TemporaryDirectory() as work:
            paths = [Path(work) / "export.json", Path(work) / "times.json"]
            encoded = [json.dumps(data, default=float) for data in (export, times)]
            for path, data in zip(paths, encoded):
                path.write_text(data, encoding="utf-8")
            command = [sys.executable, "-B", str(script), str(paths[0]), "--purchased-at-map", str(paths[1])]
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), report)
            self.assertNotIn("Тестовый творог", result.stdout + result.stderr)
            self.assertNotIn("synthetic-purchase", result.stdout + result.stderr)
            self.assertEqual([path.read_text(encoding="utf-8") for path in paths], encoded)


if __name__ == "__main__":
    unittest.main()
