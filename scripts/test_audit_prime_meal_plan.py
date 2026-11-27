"""Verify the PRIME planner's contract using synthetic portable exports."""

from decimal import Decimal
from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
from shutil import copyfile
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError, read_export
from plan_prime_meals import api_name, exact_protein, plan, whole_grams


DAY = "2026-11-01"
OTHER_DAY = "2026-11-02"
PRIVATE = "fixture-personal-data"


def record(identifier, day=DAY, active=1):
    return {"id": identifier, "kind": "meal", "active": active, "observed_date": day}


def detail(identifier, **values):
    return {"record_id": identifier, "food": PRIVATE, "portion": "125 г", "protein_g": None,
            "calories": None, "fat_g": None, "carbs_g": None, **values}


def link(identifier, record_id):
    return {"id": identifier, "record_id": record_id}


def export(records, details, consumptions=(), enrichments=()):
    return {"schema_version": 1, "scope": "all", "tables": {
        "records": records, "meal_records": details, "nutrition_consumptions": list(consumptions),
        "nutrition_meal_enrichments": list(enrichments),
    }}


def plan_document(document):
    return plan(read_export(StringIO(json.dumps(document))))


class PrimeMealPlanTests(unittest.TestCase):
    def test_candidates_preserve_day_whole_mass_known_zero_and_unknown_protein(self):
        source = export(
            [record("a"), record("b"), record("c", OTHER_DAY), record("d")],
            [detail("c"), detail("b", protein_g=0), detail("a", protein_g=0.125, food="\u0085Йогурт🙂\u202f"),
             detail("d", portion="40 г", protein_g=0.001)],
        )
        report, candidates = plan_document(source)
        self.assertEqual(report["total_meals"], 4)
        self.assertEqual(report["candidate_meals"], 4)
        self.assertEqual(sum(report["excluded"].values()), 0)
        self.assertEqual(report["days"], {
            DAY: {"meal_count": 3, "meals_with_protein": 3, "known_protein_mg": 126},
            OTHER_DAY: {"meal_count": 1, "meals_with_protein": 0, "known_protein_mg": None},
        })
        self.assertEqual(candidates[0], {
            "body": {"name": "Йогурт🙂", "date": DAY, "grams": 125, "protein_mg_per_100g": 100},
            "idempotency_key": "prime-meal-" + sha256(b"a").hexdigest(),
            "expected_protein_mg": 125,
        })
        self.assertEqual([item["body"]["protein_mg_per_100g"] for item in candidates[1:]], [0, None, 2])
        self.assertEqual([item["expected_protein_mg"] for item in candidates[1:]], [0, None, 1])
        for table in ("records", "meal_records"):
            source["tables"][table].reverse()
        self.assertEqual(plan_document(source), (report, candidates))

    def test_classifies_each_excluded_source_once_by_precedence(self):
        reasons = ["inactive", "undated", "linked_consumption", "enriched_meal", "ambiguous_mass",
                   "unsupported_nutrients", "unsupported_name", "unrepresentable_protein"]
        records = [record("inactive", active=0), record("undated", day=None)] + [
            record(reason) for reason in reasons[2:]
        ]
        details = [detail(reason, portion="≈ 125 г", calories=20) for reason in reasons[:5]] + [
            detail("unsupported_nutrients", carbs_g=0, food=""),
            detail("unsupported_name", food="🙂" * 161),
            detail("unrepresentable_protein", portion="180 г", protein_g=0.001),
        ]
        report, candidates = plan_document(export(records, details,
            [link("consumed", "linked_consumption"), link("old", "inactive")],
            [link("first", "enriched_meal"), link("second", "enriched_meal"), link("also", "linked_consumption")],
        ))
        self.assertEqual(candidates, [])
        self.assertEqual(report["total_meals"], 8)
        self.assertEqual(report["candidate_meals"], 0)
        self.assertEqual(report["excluded"], dict.fromkeys(reasons, 1))
        self.assertEqual(report["days"], {})

    def test_checks_whole_grams_and_name_against_api_boundaries(self):
        for raw, value in (("1г", 1), ("  125,00\u00a0г ", 125), ("100000 G", 100_000)):
            with self.subTest(raw=raw):
                self.assertEqual(whole_grams(raw), value)
        for raw in (None, 125, "125", "≈125 г", "120–130 г", "125,5 г", "125 мл", "125 г (вес)",
                    "100 000 г", "0 г", "100001 г", "9" * 4500 + " г"):
            with self.subTest(expected=None, sample=raw if not isinstance(raw, str) else raw[:30]):
                self.assertIsNone(whole_grams(raw))
        self.assertEqual(api_name(" \u0085" + "🙂" * 160 + "\u202f"), "🙂" * 160)
        self.assertEqual(api_name("\u001cЕда\u001f"), "\u001cЕда\u001f")
        for raw in (None, "", " \u0085 ", "🙂" * 161, "Еда\x00", "Еда\ud800"):
            self.assertIsNone(api_name(raw))

    def test_only_accepts_density_that_round_trips_exactly_like_lately(self):
        self.assertIsNone(exact_protein(125, Decimal("0.0005")))
        self.assertIsNone(exact_protein(180, Decimal("0.001")))
        self.assertIsNone(exact_protein(5, Decimal("5.001")))
        self.assertEqual(exact_protein(40, Decimal("0.001")), (2, 1))
        for grams in (1, 39, 100, 125, 180, 333, 100_000):
            for original_density in (0, 1, 33, 950, 99_999, 100_000):
                expected = (grams * original_density + 50) // 100
                density, amount = exact_protein(grams, Decimal(expected) / 1000)
                self.assertEqual(amount, expected)
                self.assertEqual((grams * density + 50) // 100, expected)

    def test_checks_full_projection_and_both_link_tables(self):
        for table in ("nutrition_consumptions", "nutrition_meal_enrichments"):
            for links in (None, [link("dangling", "bad")], [link("not-a-meal", "journal")],
                          [link("duplicate", "a"), link("duplicate", "a")], [{"record_id": "a"}]):
                source = export([record("a"), {"id": "journal", "kind": "journal"}], [detail("a")])
                if links is None:
                    del source["tables"][table]
                else:
                    source["tables"][table] = links
                with self.subTest(table=table, links=links), self.assertRaises(AuditError):
                    plan_document(source)
        with self.assertRaises(AuditError):
            plan_document(export([record("a")], [detail("a")], [link("one", "a"), link("two", "a")]))
        with self.assertRaises(AuditError):
            plan_document(export([record("a")], []))

    def test_cli_reports_only_aggregates_and_uses_no_output_file(self):
        source = export([record(PRIVATE)], [detail(PRIVATE, protein_g=3)])
        scripts = Path(__file__).parent
        with TemporaryDirectory() as directory:
            work = Path(directory)
            script = work / "plan_prime_meals.py"
            copyfile(scripts / script.name, script)
            copyfile(scripts / "audit_prime_meals.py", work / "audit_prime_meals.py")
            path = work / f"{PRIVATE}.json"
            original = json.dumps(source)
            path.write_text(original, encoding="utf-8")
            files = set(work.iterdir())
            command = [sys.executable, script, path]
            completed = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(completed.returncode, 0, completed.stderr)
            self.assertEqual(json.loads(completed.stdout)["candidate_meals"], 1)
            for secret in (PRIVATE, "idempotency_key", "protein_mg_per_100g"):
                self.assertNotIn(secret, completed.stdout)
            self.assertEqual(path.read_text(encoding="utf-8"), original)
            self.assertEqual(set(work.iterdir()), files)

            source["tables"]["nutrition_consumptions"] = [link("orphan", PRIVATE + "-different")]
            path.write_text(json.dumps(source), encoding="utf-8")
            completed = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(completed.returncode, 1)
            self.assertEqual(completed.stdout, "")
            self.assertNotIn(PRIVATE, completed.stderr)
