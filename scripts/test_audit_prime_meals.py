"""Verify the offline PRIME meal audit with synthetic portable exports."""

from copy import deepcopy
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError, NUTRIENTS, audit, read_export


PRIVATE_MARKER = "fixture-private-data"
DAY = "2026-11-01"
OTHER_DAY = "2026-10-31"


def record(identifier, day=DAY, active=1):
    return {"id": identifier, "kind": "meal", "active": active, "observed_date": day, "raw_json": PRIVATE_MARKER}


def meal(record_id, **amounts):
    return {"record_id": record_id, "food": PRIVATE_MARKER, **dict.fromkeys(NUTRIENTS), **amounts}


def export(records, meals):
    return {"schema_version": 1, "scope": "all", "tables": {
        "records": records, "meal_records": meals,
        "record_revisions": [{"before_json": PRIVATE_MARKER, "after_json": PRIVATE_MARKER}],
    }}


def normalized(document):
    return read_export(StringIO(json.dumps(document)))


class PrimeMealAuditTests(unittest.TestCase):
    def test_groups_saved_values_by_calendar_date_and_keeps_zero_distinct(self):
        source = export(
            [record("a"), record("b"), record("c", OTHER_DAY), record("hidden", active=0),
             record("undated", None), {"id": "unrelated", "kind": "journal"}],
            [meal("a", calories=0, protein_g=0.1), meal("undated", carbs_g=4), meal("b", protein_g=0.2, fat_g=0),
             meal("hidden", calories=100, protein_g=4, fat_g=5, carbs_g=6), meal("c")],
        )
        result = audit(normalized(source))
        self.assertEqual((result["total_meals"], result["inactive_meals"]), (5, 1))
        self.assertEqual(list(result["days"]), [OTHER_DAY, DAY])
        self.assertEqual(result["days"][DAY], {
            "meal_count": 2, "nutrients": {
                "calories": {"known_count": 1, "sum": "0"},
                "protein_g": {"known_count": 2, "sum": "0.3"},
                "fat_g": {"known_count": 1, "sum": "0"},
                "carbs_g": {"known_count": 0, "sum": None},
            },
        })
        self.assertEqual(result["days"][OTHER_DAY]["meal_count"], 1)
        self.assertTrue(all(field == {"known_count": 0, "sum": None}
                            for field in result["days"][OTHER_DAY]["nutrients"].values()))
        self.assertEqual(result["undated"]["meal_count"], 1)
        self.assertEqual(result["undated"]["nutrients"]["carbs_g"], {"known_count": 1, "sum": "4"})
        self.assertNotIn(PRIVATE_MARKER, json.dumps(result))
        for field in ("records", "meal_records"):
            source["tables"][field].reverse()
        self.assertEqual(json.dumps(audit(normalized(source))), json.dumps(result))

    def test_empty_export_has_present_but_empty_undated_bucket(self):
        result = audit(normalized(export([], [])))
        self.assertEqual((result["total_meals"], result["inactive_meals"], result["days"]), (0, 0, {}))
        self.assertEqual(result["undated"]["meal_count"], 0)
        self.assertEqual(result["undated"]["nutrients"], {
            name: {"known_count": 0, "sum": None} for name in NUTRIENTS
        })

    def test_large_and_small_exported_numbers_add_without_rounding(self):
        source = normalized(export([record("a"), record("b")],
                                   [meal("a", calories=1e308), meal("b", calories=5e-324)]))
        result = audit(source)
        self.assertEqual(result["days"][DAY]["nutrients"]["calories"], {
            "known_count": 2, "sum": "1" + "0" * 308 + "." + "0" * 323 + "5"
        })

    def test_rejects_duplicates_orphans_missing_details_and_incorrect_row_types(self):
        cases = [
            export([record("a"), record("a")], [meal("a")]),
            export([record("a")], [meal("a"), meal("a")]),
            export([], [meal(PRIVATE_MARKER)]),
            export([{"id": "a", "kind": "weight"}], [meal("a")]),
            export([record("a")], []),
            export([record("a", active=0)], []),
            export([record("a")], [meal("a", calories=-1)]),
            export([record("a")], [meal("a", calories="10")]),
            export([record("a")], [meal("a", calories=True)]),
            export([record("a")], [{"record_id": "a", "calories": None}]),
            export([record("a", active=True)], [meal("a")]),
            export([record("a", active=1.0)], [meal("a")]),
            export([record("a", "2026-02-30")], [meal("a")]),
            export([{"id": 1, "kind": "meal", "active": 1, "observed_date": DAY}], [meal("a")]),
            export([{"id": "a", "kind": "meal", "active": 1}], [meal("a")]),
        ]
        for index, document in enumerate(cases):
            with self.subTest(index=index), self.assertRaises(AuditError) as rejection:
                audit(normalized(document))
            self.assertNotIn(PRIVATE_MARKER, str(rejection.exception))

    def test_requires_complete_v1_export_and_unambiguous_json(self):
        source = export([], [])
        for change in (
            {"schema_version": 2}, {"schema_version": True}, {"schema_version": 1.0},
            {"scope": "period_with_related_context"}, {"selection": {}}, {"tables": {"records": []}},
        ):
            candidate = {**deepcopy(source), **change}
            with self.subTest(change=change), self.assertRaises(AuditError):
                audit(normalized(candidate))
        for content in ('{"scope":"period","scope":"all"}', '{"amount": NaN}', '{"amount": Infinity}', '{"x":'):
            with self.subTest(content=content), self.assertRaises(AuditError):
                read_export(StringIO(content))

    def test_cli_failures_leave_stdout_empty_and_do_not_echo_private_input(self):
        script = Path(__file__).with_name("audit_prime_meals.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE_MARKER}.json"
            for content in (None, '{"raw": "' + PRIVATE_MARKER, json.dumps(export([], [meal(PRIVATE_MARKER)]))):
                with self.subTest(content_is_missing=content is None):
                    if content is not None:
                        path.write_text(content, encoding="utf-8")
                    result = subprocess.run([sys.executable, script, path], capture_output=True, text=True, timeout=5)
                    self.assertEqual(result.returncode, 1)
                    self.assertEqual(result.stdout, "")
                    self.assertTrue(result.stderr)
                    self.assertNotIn(PRIVATE_MARKER, result.stderr)
