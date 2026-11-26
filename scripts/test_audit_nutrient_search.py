"""Deterministic contract checks for the nutrient audit harness."""

from copy import deepcopy
from datetime import datetime, timezone
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from audit_nutrient_search import (
    AuditError, audited_product, compare_expected, isolated_environment, load_fixtures, published_catalogs,
    summarize, validate_database_url,
)


PRODUCT_ID = "93a2f7b5-3f40-4f4a-b453-0853784d3c62"
READING_ID = "43f571f9-ecc4-437d-8a1b-3a99c8955abf"
OFF = "open_food_facts"
USDA = "usda_food_data_central"
ABSENT = (404, {"code": "nutrient_search_not_found"})


def nutrient(code="protein", **updates):
    return {"nutrient_code": code, "amount_milli": 5000, "unit": "g",
            "basis_milli": 100_000, "basis_unit": "g", **updates}


def fixture():
    return {
        "id": "salt-label", "market": "RU", "identity_source_url": "https://example.test/salt?tracking=private",
        "product": {"name": "Тестовая соль", "identity": {
            "gtin": "5901234123457", "variant": {
                "brand": "Тестовая марка", "name": "Соль", "package_quantity_milli": 500_000, "package_unit": "g",
            },
        }},
        "panels": [{"side": "back", "source_url": "https://example.test/label", "text": "На 100 г\nБелки: 5 г"}],
        "expected": [nutrient(side="back")],
    }


def outcome(source, status, *nutrients):
    return {"source": source, "status": status, "source_url": "https://example.test/catalog?api_key=secret",
            "nutrients": nutrients}


def external(source, status="found", **updates):
    return {**nutrient(**updates), "source": source, "status": status, "provenance": {"source_url": "https://example.test/value"}}


class FakeAPI:
    def __init__(self, replies):
        self.replies = iter(replies)
        self.timestamp = 0.0
        self.calls = []

    def request(self, path, method="GET", payload=None, operation=None, *, timeout=3):
        self.calls.append((method, path, payload, operation))
        status, body, latency = next(self.replies)
        self.timestamp += latency
        return status, body

    def advance(self, seconds):
        self.timestamp += seconds

    def now(self):
        return self.timestamp


def run_fixture(api, mode, enabled, deadline=2):
    return audited_product(api, fixture(), mode, enabled, deadline, 0.1, clock=api.now, sleep=api.advance,
                           wall_clock=lambda: datetime(2026, 1, 1, tzinfo=timezone.utc))


class AuditSafetyTest(unittest.TestCase):
    def test_public_packaging_fixtures_are_valid(self):
        path = Path(__file__).parent / "fixtures" / "nutrient_search_packages.json"
        packages = load_fixtures(path)
        self.assertTrue({"RU", "US"}.issubset(item["market"] for item in packages))

    def test_database_guard_and_clean_environment(self):
        for dsn in (
            "",
            "postgresql://test@db.example.test:55464/lately_nutrient_audit_good",
            "postgresql://test@localhost:55464/lately_nutrient_audit_good",
            "postgresql://test@127.0.0.1:55464/postgres",
            "postgresql://test@127.0.0.1:55464/lately_nutrient_audit_good?host=remote",
            "postgresql://test@127.0.0.1:55464/lately_nutrient_audit_good?dbname=real",
            "postgresql://test@127.0.0.1/lately_nutrient_audit_good",
            "postgresql://test:private@127.0.0.1:55464/lately_nutrient_audit_good?sslmode=require",
        ):
            with self.subTest(dsn=dsn):
                with self.assertRaises(AuditError) as error:
                    validate_database_url(dsn)
                self.assertNotIn("private", str(error.exception))

        database = validate_database_url("postgres://test:pass%40word@[::1]:55464/lately_nutrient_audit_packages")
        self.assertEqual(database.host, "::1")
        self.assertEqual(database.connection_url(),
                         "postgresql://test:pass%40word@[::1]:55464/lately_nutrient_audit_packages?sslmode=disable")
        env = isolated_environment({
            "DAILY_DATABASE_URL": "real", "DAILY_DEV_TOKEN": "token", "DAILY_AUTH_MODE": "oidc",
            "DAILY_FOOD_DATA_CENTRAL_API_KEY": "public test key", "PGHOST": "remote", "PATH": "/bin",
        })
        self.assertEqual(env, {"DAILY_FOOD_DATA_CENTRAL_API_KEY": "public test key", "PATH": "/bin"})

    def test_fresh_database_probe_refuses_existing_tables(self):
        database = validate_database_url("postgresql://test:private@127.0.0.1:55464/lately_nutrient_audit_good")
        with patch("audit_nutrient_search.subprocess.run") as run:
            run.return_value.returncode, run.return_value.stdout = 0, b"f\n"
            with self.assertRaisesRegex(AuditError, "already contains tables"):
                database.assert_empty("psql", {"PATH": "/bin"})
            self.assertNotIn("private", repr(run.call_args.args))
            self.assertEqual(run.call_args.kwargs["env"]["PGHOST"], "127.0.0.1")
            run.return_value.stdout = b"t\n"
            database.assert_empty("psql", {"PATH": "/bin"})

    def test_fixture_validation_keeps_ranges_and_declared_serving_mass(self):
        package = fixture()
        package["serving_mass_milli"] = 32_000
        package["expected"].append({
            "nutrient_code": "iodine", "min_milli": 25_000, "max_milli": 55_000, "unit": "ug",
            "basis_milli": 1_000, "basis_unit": "g", "side": "back",
        })
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "fixture.json"
            path.write_text(json.dumps({"packages": [package]}), encoding="utf-8")
            self.assertEqual(load_fixtures(path), [package])
            duplicate = deepcopy(package)
            duplicate["id"] = "second"
            duplicate["product"]["identity"]["gtin"] = "05901234123457"
            path.write_text(json.dumps({"packages": [package, duplicate]}), encoding="utf-8")
            with self.assertRaises(AuditError):
                load_fixtures(path)


class NutrientComparisonTest(unittest.TestCase):
    def test_exact_range_across_units_and_basis_does_not_accept_a_point(self):
        expected = nutrient("iodine", amount_milli=None, min_milli=25_000, max_milli=55_000,
                            unit="ug", basis_milli=1_000, side="back")
        point = external(OFF, unit="mg", amount_milli=2500)
        point["nutrient_code"] = "iodine"
        self.assertEqual(compare_expected(expected, [point])["result"], "missing")
        ranged = {**point, "amount_milli": None, "min_milli": 2500, "max_milli": 5500}
        self.assertEqual(compare_expected(expected, [ranged])["result"], "matched")
        ranged["max_milli"] = 5499
        self.assertEqual(compare_expected(expected, [ranged])["result"], "wrong")

    def test_normalizes_serving_only_with_explicit_mass_and_never_converts_ml(self):
        expected = nutrient(amount_milli=4000, basis_unit="serving", basis_milli=1000, side="back")
        per_100g = external(USDA, amount_milli=12_500)
        self.assertEqual(compare_expected(expected, [per_100g])["result"], "missing")
        self.assertEqual(compare_expected(expected, [per_100g], 32_000)["result"], "matched")
        self.assertEqual(compare_expected(expected, [{**per_100g, "basis_unit": "ml"}], 32_000)["result"], "missing")

    def test_competing_compatible_package_values_are_wrong_even_when_one_matches(self):
        back = {**nutrient(), "source": "packaging", "status": "extracted",
                "provenance": {"side": "back", "quote": "Белки: 5 г"}}
        front = {**back, "amount_milli": 5200, "provenance": {"side": "front", "quote": "Белки: 5,2 г"}}
        checked = compare_expected(nutrient(side="back"), [back, front, external(OFF)])
        self.assertEqual(checked["result"], "wrong")
        self.assertEqual(checked["selected_source"], "packaging")
        self.assertEqual(checked["by_source"][0]["reason"], "conflicting_values")
        self.assertEqual(checked["by_source"][1]["result"], "matched")

    def test_duplicate_compatibility_projection_is_not_a_second_attempt(self):
        primary = outcome(OFF, "no_supported_values")
        backup = outcome(USDA, "found", nutrient())
        search = {"external_results": [primary, backup], "external_result": primary}
        self.assertEqual(published_catalogs(search), [primary, backup])


class NutrientSearchAuditFlowTest(unittest.TestCase):
    def test_package_flow_counts_only_asserted_nutrients_with_published_provenance(self):
        item = fixture()
        reading = {"id": READING_ID, "panels": item["panels"], "claims": [
            {**nutrient(), "status": "extracted", "panel_index": 1, "line_number": 2, "quote": "Белки: 5 г"},
            {**nutrient("fiber"), "status": "extracted", "panel_index": 1, "line_number": 3, "quote": "Клетчатка: 5 г"},
        ]}
        queued = {"product_id": PRODUCT_ID, "status": "queued"}
        found = {"product_id": PRODUCT_ID, "status": "found", "package_reading_id": READING_ID}
        api = FakeAPI([(201, {"id": PRODUCT_ID}, 0.2), (201, reading, 0.3), (*ABSENT, 0.1),
                       (201, {}, 0.2), (200, queued, 0.1), (200, found, 0.1)])
        report = run_fixture(api, "packages", enabled=[OFF])
        self.assertEqual([(method, path.split("/")[-1]) for method, path, *_ in api.calls], [
            ("POST", "products"), ("POST", "package-readings"), ("GET", "nutrient-search"),
            ("POST", "manual"), ("GET", "nutrient-search"), ("GET", "nutrient-search"),
        ])
        self.assertEqual(report["usable_observations"], 2)
        self.assertEqual(report["timing"]["first_matched_exact_seconds"], 0.5)
        self.assertEqual(report["timing"]["first_value_seconds"], 0.5)
        self.assertEqual(summarize([report])["expected_values"], 1)
        comparison = report["comparisons"][0]
        self.assertEqual(comparison["selected_source"], "packaging")
        self.assertEqual(comparison["by_source"][0]["observations"][0]["provenance"]["quote"], "Белки: 5 г")
        serialized = json.dumps(report)
        for leaked in (PRODUCT_ID, READING_ID, "tracking=private"):
            self.assertNotIn(leaked, serialized)

    def test_catalog_first_published_retry_classifies_explanation_without_waiting(self):
        search = {"product_id": PRODUCT_ID, "status": "no_local_evidence",
                  "external_result": outcome(OFF, "unavailable"), "next_attempt_at": "2026-01-01T00:05:00Z"}
        api = FakeAPI([(201, {"id": PRODUCT_ID}, 0.1), (*ABSENT, 0.1), (201, {}, 0.2), (200, search, 0.1)])
        report = run_fixture(api, "catalogs", enabled=[OFF, USDA])
        self.assertEqual(report["completion"], "retry_scheduled")
        self.assertEqual(report["next_attempt_at"], search["next_attempt_at"])
        self.assertEqual(report["catalog_statuses"][USDA]["status"], "not_attempted")
        self.assertEqual(report["timing"]["first_explanation"], "retry_scheduled")
        self.assertEqual(report["timing"]["first_explanation_seconds"], 0.3)
        self.assertIsNone(report["timing"]["first_value_seconds"])
        self.assertEqual(summarize([report])["provider_outcomes_by_catalog"], {OFF: 1, USDA: 0})
        self.assertNotIn("api_key=secret", json.dumps(report))

    def test_response_after_deadline_does_not_create_observed_result(self):
        search = {"product_id": PRODUCT_ID, "status": "found", "external_result": outcome(OFF, "found", nutrient())}
        api = FakeAPI([(201, {"id": PRODUCT_ID}, 0.1), (*ABSENT, 0.1), (201, {}, 0.2), (200, search, 1.0)])
        report = run_fixture(api, "catalogs", enabled=[OFF], deadline=0.5)
        self.assertEqual(report["completion"], "timeout")
        self.assertFalse(report["timing"]["outcome_within_deadline"])
        self.assertEqual(report["catalog_statuses"][OFF]["status"], "not_observed")
        self.assertEqual(report["catalog_statuses"][USDA]["status"], "disabled")
        self.assertEqual(report["comparisons"][0]["result"], "missing")

    def test_disabled_and_unmatched_are_distinct_explanations(self):
        local_empty = {"product_id": PRODUCT_ID, "status": "no_local_evidence"}
        for source, enabled, reason in [(None, [], "catalogs_disabled"),
                                        (outcome(OFF, "identity_mismatch"), [OFF], "identity_unmatched"),
                                        (outcome(OFF, "not_found"), [OFF], "catalog_not_found")]:
            search = dict(local_empty)
            if source:
                search["external_result"] = source
            api = FakeAPI([(201, {"id": PRODUCT_ID}, 0.1), (*ABSENT, 0.1), (201, {}, 0.2), (200, search, 0.1)])
            self.assertEqual(run_fixture(api, "catalogs", enabled)["timing"]["first_explanation"], reason)


if __name__ == "__main__":
    unittest.main()
