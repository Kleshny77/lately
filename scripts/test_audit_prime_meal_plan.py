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
PRODUCT_ID = "aaaaaaaa-1111-4111-8111-111111111111"
VERSION_ID = "bbbbbbbb-2222-4222-8222-222222222222"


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


def plan_document(document, **options):
    return plan(read_export(StringIO(json.dumps(document))), **options)


def nutrient(code, amount, unit="g", basis=100_000):
    return {"nutrient_code": code, "amount_milli": amount, "unit": unit, "basis_milli": basis, "basis_unit": "g"}


def composition(*nutrients):
    return {"id": VERSION_ID, "product_id": PRODUCT_ID, "source_url": "https://example.test/composition",
            "recorded_at": DAY + "T12:00:00Z", "nutrients": list(nutrients)}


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

    def test_explicit_version_preserves_all_four_nutrients_at_source_mass(self):
        source = export([record("a"), record("plain")], [
            detail("a", portion="150 г", calories=225, protein_g=18, fat_g=3.75, carbs_g=14.25),
            detail("plain", protein_g=0),
        ])
        version = composition(nutrient("energy", 150_000, "kcal"), nutrient("protein", 12_000),
                              nutrient("fat", 2_500_000, "mg"), nutrient("carbohydrate", 9_500_000_000, "ug"))
        baseline, plain = plan_document(source)
        self.assertEqual(baseline["excluded"]["unsupported_nutrients"], 1)
        report, candidates = plan_document(source, composition_versions={"a": version, "plain": version})
        self.assertEqual(candidates, [{
            "body": {"name": PRIVATE, "date": DAY, "grams": 150, "composition_version_id": VERSION_ID},
            "idempotency_key": "prime-meal-" + sha256(b"a").hexdigest(),
            "expected_protein_mg": 18_000,
        }, *plain])
        self.assertEqual(report["days"], {
            DAY: {"meal_count": 2, "meals_with_protein": 2, "known_protein_mg": 18_000},
        })

    def test_pinned_protein_uses_server_rounding_and_unknown_is_not_zero(self):
        source = export([record("a"), record("b", OTHER_DAY), record("c", OTHER_DAY)], [
            detail("a", fat_g=0, protein_g=0.002, portion="150 г"), detail("b", fat_g=0),
            detail("c", fat_g=0, protein_g=0),
        ])
        fat = nutrient("fat", 0)
        versions = {"a": composition(fat, nutrient("protein", 500, "mg")), "b": composition(fat),
                    "c": composition(fat, nutrient("protein", 0))}
        report, candidates = plan_document(source, composition_versions=versions)
        # 0.5 mg/100 g rounds to 1 mg/100 g and then to 2 mg at 150 g.
        self.assertEqual([item["expected_protein_mg"] for item in candidates], [2, None, 0])
        self.assertEqual(report["days"][OTHER_DAY], {"meal_count": 2, "meals_with_protein": 1, "known_protein_mg": 0})
        versions["b"], versions["c"] = versions["c"], versions["b"]
        report, candidates = plan_document(source, composition_versions=versions)
        self.assertEqual(len(candidates), 1)
        self.assertEqual(report["excluded"]["unsupported_nutrients"], 2)

    def test_skips_versions_with_unsupported_or_different_values(self):
        source = export([record("a")], [detail("a", portion="1 г", fat_g=0.0000000001)])
        report, candidates = plan_document(source, composition_versions={"a": composition(nutrient("fat", 1, "ug", 10_000))})
        self.assertEqual(candidates, [])
        self.assertEqual(report["excluded"]["unsupported_nutrients"], 1)

        fat = nutrient("fat", 0)
        source = export([record("a")], [detail("a", fat_g=0)])
        invalid_versions = (
            {**composition(fat), "id": VERSION_ID.upper()},
            {**composition(fat), "product_id": "00000000-0000-0000-0000-000000000000"},
            {**composition(fat), "nutrients": {}},
            composition(), composition(fat, fat), composition({**fat, "amount_milli": 10}),
            composition(fat, nutrient("fiber", 0)), composition(fat, nutrient("energy", 0, "kcal")),
            composition({**fat, "unit": "kcal"}), composition({**fat, "basis_unit": "ml"}),
            composition({**fat, "basis_milli": 0}), composition({**fat, "basis_milli": 2**63}),
            composition({**fat, "amount_milli": 2**63}), composition({**fat, "amount_milli": True}),
            composition({**fat, "amount_milli": None}), composition({**fat, "range_milli": {"min": 0, "max": 0}}),
        )
        for version in invalid_versions:
            with self.subTest(version=version):
                report, candidates = plan_document(source, composition_versions={"a": version})
                self.assertEqual(candidates, [])
                self.assertEqual(report["excluded"]["unsupported_nutrients"], 1)

        source = export([record("a")], [detail("a", fat_g=0, protein_g=0)])
        for protein in (nutrient("protein", 0, "g", 99_999), nutrient("protein", 0, "ug"),
                        nutrient("protein", 100_000_001, "mg")):
            with self.subTest(protein=protein):
                report, candidates = plan_document(source, composition_versions={"a": composition(fat, protein)})
                self.assertEqual(candidates, [])
                self.assertEqual(report["excluded"]["unsupported_nutrients"], 1)

    def test_mapping_cannot_enable_linked_meals(self):
        source = export([record("a")], [detail("a", fat_g=0)], [link("consumption", "a")])
        report, candidates = plan_document(source, composition_versions={"a": composition(nutrient("fat", 0))})
        self.assertEqual(candidates, [])
        self.assertEqual(report["excluded"]["linked_consumption"], 1)

    def test_composition_metadata_requires_http_sources_and_timezone_timestamp(self):
        source = export([record("a")], [detail("a", fat_g=0)])
        fat = {**nutrient("fat", 0), "source_url": "http://example.test/label"}
        version = {**composition(fat), "recorded_at": DAY + "T12:00:00.123456789Z"}
        _, candidates = plan_document(source, composition_versions={"a": version})
        self.assertEqual(len(candidates), 1)

        invalid = [
            {"recorded_at": value} for value in (
                "not-a-timestamp", DAY + "T12:00:00", DAY + "T12:00:00+00:60", "2026-02-29T12:00:00Z",
            )
        ]
        for value in ("not-a-url", "ftp://example.test/label", "https:///label", "https://user@example.test/label",
                      "https://example.test/a b", "https://example.test/\u007f", "https://example.test/\tlabel"):
            invalid.extend(({"source_url": value}, {"nutrients": [{**fat, "source_url": value}]}))
        for changes in invalid:
            with self.subTest(changes=changes):
                report, candidates = plan_document(source, composition_versions={"a": {**version, **changes}})
                self.assertEqual(candidates, [])
                self.assertEqual(report["excluded"]["unsupported_nutrients"], 1)

    def test_cli_composition_json_is_read_only_and_aggregate_only(self):
        source = export([record(PRIVATE)], [detail(PRIVATE, fat_g=0)])
        version = composition(nutrient("fat", 0))
        with TemporaryDirectory() as directory:
            path = Path(directory) / "export.json"
            mapping = Path(directory) / "versions.json"
            path.write_text(json.dumps(source), encoding="utf-8")
            encoded = json.dumps({PRIVATE: version})
            mapping.write_text(encoded, encoding="utf-8")
            command = [sys.executable, Path(__file__).with_name("plan_prime_meals.py"), path,
                       "--composition-versions", mapping]
            completed = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(completed.returncode, 0, completed.stderr)
            self.assertEqual(json.loads(completed.stdout), plan_document(source, composition_versions={PRIVATE: version})[0])
            for value in (PRIVATE, PRODUCT_ID, VERSION_ID, "idempotency_key"):
                self.assertNotIn(value, completed.stdout + completed.stderr)
            self.assertEqual(mapping.read_text(encoding="utf-8"), encoded)

            for invalid in (None, [], {PRIVATE: None}, {PRIVATE + "-missing": version}):
                with self.subTest(invalid=invalid):
                    if invalid is not None:
                        with self.assertRaisesRegex(AuditError, "Сопоставление составов"):
                            plan_document(source, composition_versions=invalid)
                    mapping.write_text(json.dumps(invalid), encoding="utf-8")
                    rejected = subprocess.run(command, capture_output=True, text=True, timeout=5)
                    self.assertEqual((rejected.returncode, rejected.stdout), (1, ""))
                    self.assertIn("Сопоставление составов", rejected.stderr)
                    self.assertNotIn(PRIVATE, rejected.stderr)

    def test_cli_reports_only_aggregates_and_uses_no_output_file(self):
        source = export([record(PRIVATE)], [detail(PRIVATE, protein_g=3)])
        scripts = Path(__file__).parent
        with TemporaryDirectory() as directory:
            work = Path(directory)
            script = work / "plan_prime_meals.py"
            copyfile(scripts / script.name, script)
            copyfile(scripts / "audit_prime_meals.py", work / "audit_prime_meals.py")
            copyfile(scripts / "meal_packaging_evidence.py", work / "meal_packaging_evidence.py")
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
