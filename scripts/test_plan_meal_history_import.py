"""Check the narrow native meal history import without opening a destination."""

from decimal import Decimal
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError
from plan_meal_history_import import plan, synthetic_fixture


def replace_raw_cell(export, checkpoint, index, value):
    tables = export["tables"]
    checkpoint["baseline"]["raw"][index] = value
    record = tables["records"][0]
    raw = json.loads(record["raw_json"])
    raw[index] = value
    record["raw_json"] = json.dumps(raw)
    for row in tables["record_revisions"]:
        for field in ("before_json", "after_json"):
            state = json.loads(row[field])
            state["raw"][index] = value
            row[field] = json.dumps(state)


class MealHistoryImportTests(unittest.TestCase):
    def test_orders_versions_and_preserves_exact_source_values(self):
        export, checkpoint = synthetic_fixture()
        export["tables"]["record_revisions"].reverse()
        report, command = plan(export, checkpoint)
        self.assertEqual(report, {
            "schema_version": 1, "scope": "all", "planned_meals": 1, "planned_versions": 3,
            "verified_source_revisions": 2, "terminal_active": False,
        })
        self.assertEqual(command["source_record_id"], checkpoint["source_record_id"])
        initial, correction, hide = versions = command["revisions"]
        self.assertEqual([row["source_revision_id"] for row in versions], ["", *checkpoint["revision_ids"]])
        self.assertEqual([row["grams"] for row in versions], [150, 100, 100])
        self.assertEqual([row["protein_mg_per_100g"] for row in versions], [12_000, 12_000, 12_000])
        self.assertEqual([row["active"] for row in versions], [True, True, False])
        self.assertEqual([row["changed_at"] for row in versions], [
            "2000-01-02T00:00:00.123456Z", "2000-01-02T00:01:00.654321Z", "2000-01-02T00:02:00.987654Z",
        ])
        self.assertEqual(correction["source_unix"], "946771260.6543219")
        self.assertEqual([row["date"] for row in versions], ["2000-01-02"] * 3)
        self.assertEqual([row["reason"] for row in versions], ["", "Исправил граммовку", "Скрыл тестовую запись"])
        self.assertEqual(initial["source_raw"], checkpoint["baseline"]["raw"])
        self.assertEqual(correction["source_raw"], hide["source_raw"])
        self.assertEqual([row["source_raw"][1] for row in versions], ["01:05"] * 3)
        for row in versions:
            self.assertNotIn("consumed_at", row)

    def test_checkpoint_counts_ids_and_anchors_the_first_before_state(self):
        for defect, message in (
            ("missing", "отдельная контрольная точка"),
            ("missing_revision", "Число или ID исходных правок"),
            ("different_id", "Число или ID исходных правок"),
            ("baseline_raw", "Начало или последовательность истории"),
            ("baseline_time", "время создания"),
        ):
            with self.subTest(defect=defect), self.assertRaisesRegex(AuditError, message):
                export, checkpoint = synthetic_fixture()
                revisions = export["tables"]["record_revisions"]
                if defect == "missing":
                    checkpoint = None
                elif defect == "missing_revision":
                    del revisions[0]
                elif defect == "different_id":
                    revisions[0]["id"] = "some-other-edit"
                elif defect == "baseline_raw":
                    checkpoint["baseline"]["raw"][4] = "200 г"
                else:
                    checkpoint["baseline"]["created_at"] += Decimal("0.000001")
                plan(export, checkpoint)

    def test_rejects_discontinuity_other_edits_and_terminal_projection_drift(self):
        for defect, message in (
            ("broken_chain", "Начало или последовательность истории"),
            ("changed_date", "Первая правка"),
            ("hide_edits_raw", "только скрывать"),
            ("record_visibility", "Конец истории расходится с исходной записью"),
            ("meal_projection", "Конец истории расходится с сохранённой проекцией"),
        ):
            with self.subTest(defect=defect), self.assertRaisesRegex(AuditError, message):
                export, checkpoint = synthetic_fixture()
                tables = export["tables"]
                correction, hide = tables["record_revisions"]
                if defect == "broken_chain":
                    hide["before_json"] = correction["before_json"]
                elif defect == "changed_date":
                    state = json.loads(correction["after_json"])
                    state["raw"][0] = "2000-01-03"
                    correction["after_json"] = hide["before_json"] = json.dumps(state)
                elif defect == "hide_edits_raw":
                    state = json.loads(hide["after_json"])
                    state["raw"][10] = "Другая пометка"
                    hide["after_json"] = json.dumps(state)
                elif defect == "record_visibility":
                    tables["records"][0]["active"] = 1
                else:
                    tables["meal_records"][0]["protein_g"] = 13
                plan(export, checkpoint)

    def test_fences_extra_nutrients_links_and_enrichment_history(self):
        for table in ("nutrition_consumptions", "nutrition_meal_enrichments", "nutrition_meal_enrichment_history"):
            with self.subTest(table=table), self.assertRaisesRegex(AuditError, "Связанная или обогащённая запись"):
                export, checkpoint = synthetic_fixture()
                export["tables"][table] = [{"id": "extra", "record_id": checkpoint["source_record_id"]}]
                plan(export, checkpoint)
        export, checkpoint = synthetic_fixture()
        replace_raw_cell(export, checkpoint, 5, "0")
        export["tables"]["meal_records"][0]["calories"] = 0
        with self.assertRaisesRegex(AuditError, "дополнительные значения нутриентов"):
            plan(export, checkpoint)
        export, checkpoint = synthetic_fixture()
        export["tables"]["packaging_bindings"] = [{"target_kind": "purchase_item", "target_id": "1"}]
        plan(export, checkpoint)
        export["tables"]["packaging_bindings"].append({"target_kind": "record", "target_id": checkpoint["source_record_id"]})
        with self.assertRaisesRegex(AuditError, "составом упаковки"):
            plan(export, checkpoint)

    def test_matches_destination_bounds_for_raw_cells_and_unknown_protein(self):
        export, checkpoint = synthetic_fixture()
        replace_raw_cell(export, checkpoint, 10, "ё" * 8000)
        replace_raw_cell(export, checkpoint, 6, "")
        export["tables"]["meal_records"][0]["protein_g"] = None
        _, command = plan(export, checkpoint)
        self.assertEqual([revision["protein_mg_per_100g"] for revision in command["revisions"]], [None] * 3)
        for malformed in (" ", "0e0000"):
            with self.subTest(malformed=malformed), self.assertRaisesRegex(AuditError, "белок или пустое поле"):
                replace_raw_cell(export, checkpoint, 6, malformed)
                plan(export, checkpoint)
        replace_raw_cell(export, checkpoint, 6, "")
        replace_raw_cell(export, checkpoint, 10, "ё" * 8001)
        with self.assertRaisesRegex(AuditError, "исходный массив"):
            plan(export, checkpoint)

    def test_cli_prints_only_counts_for_inputs_and_reserves_payload_for_synthetic_mode(self):
        script = Path(__file__).with_name("plan_meal_history_import.py")
        export, checkpoint = synthetic_fixture()
        expected_report, expected_command = plan(export, checkpoint)
        command = [sys.executable, "-B", str(script)]
        fixture = subprocess.run([*command, "--synthetic-plan"], capture_output=True, text=True, timeout=5)
        self.assertEqual(fixture.returncode, 0, fixture.stderr)
        self.assertEqual(json.loads(fixture.stdout), expected_command)
        with TemporaryDirectory() as work:
            root = Path(work)
            export_path, checkpoint_path = root / "export.json", root / "checkpoint.json"
            for path, data in ((export_path, export), (checkpoint_path, checkpoint)):
                path.write_text(json.dumps(data, default=float), encoding="utf-8")
            arguments = [str(export_path), "--checkpoint", str(checkpoint_path)]
            result = subprocess.run([*command, *arguments], capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), expected_report)
            self.assertNotIn(checkpoint["source_record_id"], result.stdout + result.stderr)
            self.assertNotIn("Тестовый творог", result.stdout + result.stderr)
            mixed = subprocess.run([*command, "--synthetic-plan", *arguments], capture_output=True, text=True, timeout=5)
            self.assertEqual(mixed.returncode, 2)
            self.assertEqual(mixed.stdout, "")


if __name__ == "__main__":
    unittest.main()
