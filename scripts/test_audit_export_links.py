"""Check a complete synthetic meal, stock, history and attachment export offline."""

from base64 import b64decode, b64encode
from copy import deepcopy
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_export_links import audit
from audit_prime_meals import AuditError, read_export
from demo_linked_import import PNG_SHA256, PNG_SIZE, synthetic_export as linked_fixture


DAY = "2000-01-02"
HIDDEN_ID = "synthetic-hidden-private-meal"


def fixture():
    original = linked_fixture()
    tables = {name: [] for name in (
        "records", "meal_records", "record_revisions", "nutrition_purchases", "nutrition_receipt_keys",
        "nutrition_purchase_items", "nutrition_purchase_item_originals", "nutrition_products",
        "inventory_lot_config", "inventory_servings", "nutrition_consumptions",
    )}
    for position, fd, package_size, grams, protein in ((1, "41", 150, 121, 4.84), (2, "42", 300, 181, 7.24)):
        purchase, product, meal, consumption = (f"synthetic-private-{kind}-{fd}"
                                                 for kind in ("purchase", "product", "meal", "consumption"))
        item = {"id": position, "purchase_id": purchase, "product_id": product,
                "name": "Тестовая позиция", "quantity_unit": "г", "quantity": 300}
        tables["nutrition_purchases"].append({"id": purchase, "purchased_on": DAY})
        tables["nutrition_receipt_keys"].append({"receipt_key": f"00001:{fd}:00003", "purchase_id": purchase})
        tables["nutrition_products"].append({"id": product, "name": "Тестовый творог"})
        tables["nutrition_purchase_items"].append(item)
        tables["inventory_lot_config"].append({"item_id": position, "product_id": None, "closed_at": "",
                                               "package_size": package_size, "package_unit": "g"})
        tables["nutrition_purchase_item_originals"].append({
            "item_id": position, "original_json": json.dumps({"package_size": package_size, "package_unit": "g",
                                                             "product_id": None, "identity_at_import": {"product_id": product}}),
        })
        tables["records"].append({"id": meal, "kind": "meal", "observed_date": DAY, "active": 1})
        tables["meal_records"].append({"record_id": meal, "portion": f"{grams} г", "calories": None, "protein_g": protein,
                                      "fat_g": None, "carbs_g": None})
        tables["nutrition_consumptions"].append({"id": consumption, "record_id": meal, "product_id": product,
                                                 "identity_confirmed": 1, "batch_id": None, "portion_unit": "g",
                                                 "portion_min": grams, "portion_max": grams})
        tables["inventory_servings"].append({"item_id": position, "consumption_id": consumption, "finish_lot": 0,
                                             "basis_json": json.dumps({"mode": "amount", "unit": "g", "amount_min": grams,
                                                                       "amount_max": grams, "package_size": package_size,
                                                                       "package_unit": "g"})})
    initial = [DAY, "", "", " Скрытый тестовый приём ", "150 г", "", "18", "", "", "", ""]
    corrected = list(initial)
    corrected[4], corrected[6] = " 100 г ", "12"
    before, after = {"raw": initial, "active": True}, {"raw": corrected, "active": True}
    tables["record_revisions"] = [
        {"id": "synthetic-edit", "record_id": HIDDEN_ID, "created_at": 946771260,
         "before_json": json.dumps(before), "after_json": json.dumps(after)},
        {"id": "synthetic-hide", "record_id": HIDDEN_ID, "created_at": 946771320,
         "before_json": json.dumps(after), "after_json": json.dumps({**after, "active": False})},
    ]
    tables["records"].append({"id": HIDDEN_ID, "kind": "meal", "observed_date": DAY, "raw_date": DAY,
                              "raw_json": json.dumps(corrected), "active": 0})
    tables["meal_records"].append({"record_id": HIDDEN_ID, "food": corrected[3].strip(), "portion": corrected[4].strip(),
                                  "calories": None, "protein_g": 12,
                                  "fat_g": None, "carbs_g": None})
    metadata, = original["tables"]["private_attachments"]
    tables["private_attachments"] = [{**metadata, "target_id": tables["records"][0]["id"]}]
    export = {"schema_version": 1, "scope": "all", "includes": {"originals": True},
              "tables": tables, "attachments": original["attachments"]}
    # Read numbers in the same form as a real JSON input.
    return json.dumps(export)


class UnifiedExportPreflightTests(unittest.TestCase):
    def setUp(self):
        self.encoded = fixture()
        self.export = read_export(StringIO(self.encoded))
        self.tables = self.export["tables"]

    def test_checks_a_single_graph_without_changing_the_export(self):
        original = deepcopy(self.export)
        first_record = self.tables["records"][0]
        metadata, = self.tables["private_attachments"]
        self.assertEqual((metadata["target_kind"], metadata["target_id"], metadata["sha256"]),
                         ("record", first_record["id"], PNG_SHA256))
        self.assertEqual(audit(self.export), {
            "schema_version": 1, "scope": "meal_stock_revision_attachment_links", "meals": 3, "hidden_meals": 1,
            "purchases": 2, "purchase_items": 2, "purchase_item_originals": 2, "stock_servings": 2,
            "record_revisions": 2, "revision_chains": 1, "verified_originals": 1, "verified_bytes": PNG_SIZE,
        })
        self.assertEqual(self.export, original)
        self.tables["record_revisions"].reverse()
        self.assertEqual(audit(self.export)["revision_chains"], 1)

    def test_rejects_receipt_duplicates_and_missing_graph_endpoints(self):
        for table, field, value, message in (
            ("meal_records", "record_id", "missing-meal", "не связана с записью питания"),
            ("nutrition_receipt_keys", "purchase_id", self.tables["nutrition_purchases"][1]["id"], "повторяется purchase_id"),
            ("nutrition_purchase_items", "purchase_id", "missing-purchase", "nutrition_purchases"),
            ("nutrition_purchase_item_originals", "item_id", 50, "nutrition_purchase_items"),
            ("inventory_lot_config", "item_id", 50, "осиротевших настроек партии"),
            ("inventory_lot_config", "product_id", self.tables["nutrition_products"][1]["id"], "другой товар позиции"),
            ("inventory_lot_config", "package_unit", "ml", "нужны граммы"),
            ("record_revisions", "record_id", "missing-record", "tables.records"),
        ):
            export = deepcopy(self.export)
            export["tables"][table][0][field] = value
            with self.subTest(table=table, field=field), self.assertRaisesRegex(AuditError, message):
                audit(export)

        first, second = self.tables["inventory_servings"]
        first["consumption_id"], second["consumption_id"] = second["consumption_id"], first["consumption_id"]
        with self.assertRaisesRegex(AuditError, "товар другой позиции"):
            audit(self.export)

    def test_rejects_mismatched_debit_or_original_package_size(self):
        export = deepcopy(self.export)
        export["tables"]["nutrition_purchase_item_originals"][0]["original_json"] = json.dumps({
            "package_size": 300, "package_unit": "g",
        })
        with self.assertRaisesRegex(AuditError, "Фасовка в nutrition_purchase_item_originals"):
            audit(export)
        serving = self.tables["inventory_servings"][0]
        basis = json.loads(serving["basis_json"])
        serving["basis_json"] = json.dumps({**basis, "amount_min": basis["amount_min"] - 1})
        with self.assertRaisesRegex(AuditError, "расхода расходится с сохранённым списанием"):
            audit(self.export)

    def test_rejects_two_valid_debits_exceeding_one_purchase_in_total(self):
        first_item = self.tables["nutrition_purchase_items"][0]
        second_serving = self.tables["inventory_servings"][1]
        second_serving["item_id"] = first_item["id"]
        basis = json.loads(second_serving["basis_json"])
        second_serving["basis_json"] = json.dumps({**basis, "package_size": 150})
        self.tables["nutrition_consumptions"][1]["product_id"] = first_item["product_id"]
        first_item["quantity"] = 302
        self.assertEqual(audit(self.export)["stock_servings"], 2)
        first_item["quantity"] = 300
        with self.assertRaisesRegex(AuditError, "Сумма списаний превышает приход"):
            audit(self.export)

    def test_rejects_a_contradictory_package_size_in_the_debit_basis(self):
        serving = self.tables["inventory_servings"][0]
        basis = json.loads(serving["basis_json"])
        serving["basis_json"] = json.dumps({**basis, "package_size": 300})
        with self.assertRaisesRegex(AuditError, "Фасовка в inventory_servings\\.basis_json"):
            audit(self.export)

    def test_rejects_other_product_in_either_original_reference(self):
        other_product = self.tables["nutrition_products"][1]["id"]
        for field in ("product_id", "identity_at_import"):
            export = deepcopy(self.export)
            row = export["tables"]["nutrition_purchase_item_originals"][0]
            original = json.loads(row["original_json"])
            original[field] = other_product if field == "product_id" else {"product_id": other_product}
            row["original_json"] = json.dumps(original)
            with self.subTest(field=field), self.assertRaisesRegex(AuditError, "указывает на другой товар позиции"):
                audit(export)

    def test_rejects_missing_middle_revision_and_wrong_terminal_visibility(self):
        edit, hide = self.tables["record_revisions"]
        earlier = json.loads(edit["before_json"])
        earlier["raw"][4] = "170 г"
        previous = {"id": "synthetic-previous-edit", "record_id": HIDDEN_ID, "created_at": edit["created_at"] - 1,
                    "before_json": json.dumps(earlier), "after_json": edit["before_json"]}
        self.tables["record_revisions"] = [previous, edit, hide]
        self.assertEqual(audit(self.export)["record_revisions"], 3)
        self.tables["record_revisions"] = [previous, hide]
        with self.assertRaisesRegex(AuditError, "цепочке правок есть разрыв"):
            audit(self.export)
        self.tables["record_revisions"] = [edit, hide]
        self.tables["records"][-1]["active"] = 1
        with self.assertRaisesRegex(AuditError, "Конечная версия расходится"):
            audit(self.export)

    def test_rejects_terminal_name_or_portion_projection_drift(self):
        for field, value in (("food", "Другое название"), ("portion", "120 г")):
            export = deepcopy(self.export)
            export["tables"]["meal_records"][-1][field] = value
            with self.subTest(field=field), self.assertRaisesRegex(AuditError, "Название или порция конечной версии"):
                audit(export)

    def test_rejects_original_damage_metadata_only_and_missing_owner(self):
        for defect, message in (
            ("bytes", "Содержимое оригинала расходится с SHA-256"),
            ("owner", "Владелец вложения отсутствует"),
            ("kind", "неподдерживаемый тип владельца"),
            ("metadata_only", "должна включать оригиналы"),
        ):
            export = deepcopy(self.export)
            metadata, = export["tables"]["private_attachments"]
            if defect == "bytes":
                original, = export["attachments"]
                data = b64decode(original["base64"])
                original["base64"] = b64encode(data[:-1] + bytes([data[-1] ^ 1])).decode("ascii")
            elif defect == "owner":
                metadata["target_id"] = "missing-owner"
            elif defect == "kind":
                metadata["target_kind"] = "batch"
            else:
                export["includes"]["originals"] = False
                export["attachments"] = []
            with self.subTest(defect=defect), self.assertRaisesRegex(AuditError, message):
                audit(export)
        self.tables["private_attachments"] = []
        self.export["attachments"] = []
        self.assertEqual(audit(self.export)["verified_originals"], 0)
        self.export["includes"]["originals"] = False
        with self.assertRaisesRegex(AuditError, "должна включать оригиналы"):
            audit(self.export)

    def test_unknown_nonempty_tables_fail_closed_and_cli_stays_private(self):
        self.tables["synthetic-private-unsupported"] = []
        self.assertEqual(audit(self.export)["verified_originals"], 1)
        self.tables["synthetic-private-unsupported"] = [{"field": "synthetic-secret"}]
        with self.assertRaisesRegex(AuditError, "неподдерживаемые таблицы"):
            audit(self.export)

        script = Path(__file__).with_name("audit_export_links.py")
        with TemporaryDirectory() as work:
            path = Path(work) / "export.json"
            command = [sys.executable, "-B", str(script), str(path)]
            path.write_text(self.encoded, encoding="utf-8")
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout)["verified_bytes"], PNG_SIZE)
            self.assertNotIn(PNG_SHA256, result.stdout + result.stderr)
            self.assertNotIn("synthetic-private", result.stdout + result.stderr)
            self.assertEqual(path.read_text(encoding="utf-8"), self.encoded)
            bad = json.loads(self.encoded)
            bad["tables"]["private_attachments"][0]["target_id"] = "synthetic-private-missing-owner"
            path.write_text(json.dumps(bad), encoding="utf-8")
            failed = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(failed.returncode, 1, failed.stderr)
            self.assertEqual(failed.stdout, "")
            self.assertNotIn("synthetic-private", failed.stderr)


if __name__ == "__main__":
    unittest.main()
