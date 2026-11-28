"""Exercise direct stock-serving links as exported by PRIME."""

from copy import deepcopy
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from audit_prime_meals import AuditError, read_export
from audit_prime_stock_servings import audit


PRIVATE = "synthetic-private-value"


def fixture():
    quantities = [(0.1, 0.1, "g"), (0.2, 0.3, "g"), (None, None, "unknown"), (125, 125, "ml"),
                  (1, 2, "piece"), (1, 1, "package"), (500, 500, "g")]
    rows = {
        "records": [{"id": f"meal-{i}", "kind": "meal", "active": int(i != 6), "observed_date": PRIVATE}
                    for i in range(len(quantities))],
        "nutrition_consumptions": [
            {"id": f"serving-{i}", "record_id": f"meal-{i}", "portion_min": low,
             "portion_max": high, "portion_unit": unit, "source_text": PRIVATE}
            for i, (low, high, unit) in enumerate(quantities)
        ],
        "inventory_servings": [
            {"consumption_id": f"serving-{i}", "item_id": i + 1, "finish_lot": int(i in (2, 5)),
             "basis_json": json.dumps({"mode": "remaining", "unknown_amount": True} if i == 2 else {})}
            for i in range(len(quantities))
        ],
        "nutrition_purchase_items": [
            {"id": i + 1, "purchase_id": "purchase-a" if i < 4 else "purchase-b", "name": PRIVATE}
            for i in range(len(quantities) + 1)
        ],
        "nutrition_purchases": [{"id": "purchase-a", "store": PRIVATE}, {"id": "purchase-b", "store": PRIVATE}],
    }
    rows["inventory_servings"][4]["basis_json"] = json.dumps({
        "corrected_portion": True,
        "allowed_lots": ["purchase-item:5", "purchase-item:8"],
        "previous_basis": {"allowed_lots": ["purchase-item:5", "purchase-item:8"], "amount_min": PRIVATE},
    })
    return {"schema_version": 1, "scope": "all", "tables": rows}


def audit_document(source):
    return audit(read_export(StringIO(json.dumps(source))))


class PrimeStockServingAuditTests(unittest.TestCase):
    def test_aggregates_active_exact_range_unknown_finished_and_multi_lot(self):
        source = fixture()
        expected = {
            "schema_version": 1, "scope": "all", "total_servings": 7, "active_servings": 6,
            "inactive_servings": 1, "exact": 3, "ranged": 2, "unknown": 1, "finish_lot": 2,
            "multiple_allowed_lots": 1,
            "by_unit": {
                "g": {"known_count": 2, "min_sum": "0.3", "max_sum": "0.4"},
                "ml": {"known_count": 1, "min_sum": "125", "max_sum": "125"},
                "package": {"known_count": 1, "min_sum": "1", "max_sum": "1"},
                "piece": {"known_count": 1, "min_sum": "1", "max_sum": "2"},
            },
        }
        self.assertEqual(audit_document(source), expected)
        for rows in source["tables"].values():
            rows.reverse()
        self.assertEqual(json.dumps(audit_document(source)), json.dumps(expected))

    def test_absent_empty_or_single_allowed_list_is_not_multiple_and_history_is_ignored(self):
        for embedded in (
            {"previous_basis": {"allowed_lots": [PRIVATE, "purchase-item:8"]}},
            {"allowed_lots": []},
            {"allowed_lots": ["purchase-item:5"]},
        ):
            source = fixture()
            source["tables"]["inventory_servings"][4]["basis_json"] = json.dumps(embedded)
            with self.subTest(embedded=embedded):
                self.assertEqual(audit_document(source)["multiple_allowed_lots"], 0)

    def test_zero_is_known_and_decimal_totals_keep_both_extremes(self):
        source = fixture()
        consumptions = source["tables"]["nutrition_consumptions"]
        consumptions[0].update(portion_min=5e-324, portion_max=5e-324)
        consumptions[1].update(portion_min=1e308, portion_max=1e308)
        consumptions[3].update(portion_min=0, portion_max=0)
        totals = audit_document(source)["by_unit"]
        decimal_sum = "1" + "0" * 308 + "." + "0" * 323 + "5"
        self.assertEqual(totals["g"], {"known_count": 2, "min_sum": decimal_sum, "max_sum": decimal_sum})
        self.assertEqual(totals["ml"], {"known_count": 1, "min_sum": "0", "max_sum": "0"})

    def test_empty_complete_export_and_rejection_of_partial_export(self):
        base = fixture()
        empty = {**base, "tables": dict.fromkeys(base["tables"], [])}
        self.assertEqual(audit_document(empty), {
            "schema_version": 1, "scope": "all", "total_servings": 0, "active_servings": 0,
            "inactive_servings": 0, "exact": 0, "ranged": 0, "unknown": 0, "finish_lot": 0,
            "multiple_allowed_lots": 0, "by_unit": {},
        })
        with self.assertRaises(AuditError):
            audit_document({**base, "scope": "period_with_related_context"})
        for table in base["tables"]:
            source = deepcopy(base)
            del source["tables"][table]
            with self.subTest(table=table), self.assertRaises(AuditError):
                audit_document(source)

    def test_duplicate_broken_links_and_invalid_control_fields_are_rejected(self):
        for table in fixture()["tables"]:
            source = fixture()
            source["tables"][table].append(source["tables"][table][0])
            with self.subTest(table=table), self.assertRaises(AuditError):
                audit_document(source)
        changes = [
            ("inventory_servings", 0, {"consumption_id": PRIVATE}),
            ("inventory_servings", 0, {"item_id": 99}),
            ("inventory_servings", 0, {"item_id": True}),
            ("inventory_servings", 0, {"finish_lot": True}),
            ("inventory_servings", 2, {"finish_lot": 0}),
            ("inventory_servings", 4, {"finish_lot": 1}),
            ("inventory_servings", 6, {"finish_lot": 2}),
            ("nutrition_consumptions", 0, {"record_id": PRIVATE}),
            ("nutrition_consumptions", 1, {"record_id": "meal-0"}),
            ("nutrition_consumptions", 0, {"portion_unit": PRIVATE}),
            ("nutrition_consumptions", 0, {"portion_unit": "unknown"}),
            ("nutrition_consumptions", 0, {"portion_min": True}),
            ("nutrition_consumptions", 0, {"portion_min": None}),
            ("nutrition_consumptions", 0, {"portion_min": 100}),
            ("nutrition_consumptions", 6, {"portion_max": None}),
            ("nutrition_consumptions", 6, {"portion_unit": PRIVATE}),
            ("records", 0, {"kind": "journal"}),
            ("records", 0, {"active": 1.0}),
            ("records", 6, {"active": False}),
            ("nutrition_purchase_items", 0, {"purchase_id": PRIVATE}),
            ("nutrition_purchase_items", 7, {"purchase_id": PRIVATE}),  # Additional lot only.
        ]
        for table, index, fields in changes:
            source = fixture()
            source["tables"][table][index].update(fields)
            with self.subTest(table=table, index=index, fields=fields):
                with self.assertRaises(AuditError) as rejection:
                    audit_document(source)
                self.assertNotIn(PRIVATE, str(rejection.exception))

    def test_unknown_amount_still_requires_a_saved_unit(self):
        source = fixture()
        del source["tables"]["nutrition_consumptions"][2]["portion_unit"]
        with self.assertRaisesRegex(AuditError, "portion_unit"):
            audit_document(source)

    def test_duplicated_meal_consumption_is_rejected_even_if_only_one_spends_stock(self):
        source = fixture()
        expected = audit_document(source)
        consumptions = source["tables"]["nutrition_consumptions"]
        consumptions.append({"id": "unrelated-consumption", "record_id": []})
        self.assertEqual(audit_document(source), expected)
        consumptions.append({"id": "unlinked-copy", "record_id": "meal-0"})
        with self.assertRaisesRegex(AuditError, "несколькими потреблениями"):
            audit_document(source)

    def test_broken_basis_is_rejected_without_inspecting_ignored_fields(self):
        for raw in (
            None, PRIVATE, "[]", '{"allowed_lots":[],"allowed_lots":[]}',
            '{"allowed_lots":null}', '{"allowed_lots":["purchase-item:5","purchase-item:5"]}',
            '{"allowed_lots":["purchase-item:5","purchase-item:99"]}', '{"allowed_lots":["purchase-item:8"]}',
        ):
            source = fixture()
            source["tables"]["inventory_servings"][4]["basis_json"] = raw
            with self.subTest(raw=raw), self.assertRaises(AuditError):
                audit_document(source)
        source = fixture()
        source["tables"]["inventory_servings"][6]["item_id"] = 99
        with self.assertRaises(AuditError):
            audit_document(source)

    def test_cli_has_stable_aggregate_output_and_private_errors(self):
        script = Path(__file__).with_name("audit_prime_stock_servings.py")
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.json"
            document = fixture()
            path.write_text(json.dumps(document), encoding="utf-8")
            command = [sys.executable, script, path]
            first, second = [subprocess.run(command, capture_output=True, text=True, timeout=5) for _ in range(2)]
            self.assertEqual((first.returncode, second.returncode), (0, 0), first.stderr)
            self.assertEqual(first.stdout, second.stdout)
            self.assertNotIn(PRIVATE, first.stdout + first.stderr)
            self.assertNotIn("serving-0", first.stdout)
            self.assertEqual(json.loads(first.stdout)["active_servings"], 6)
            document["tables"]["inventory_servings"][6]["consumption_id"] = PRIVATE
            path.write_text(json.dumps(document), encoding="utf-8")
            failure = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((failure.returncode, failure.stdout), (1, ""))
            self.assertTrue(failure.stderr)
            self.assertNotIn(PRIVATE, failure.stderr)
