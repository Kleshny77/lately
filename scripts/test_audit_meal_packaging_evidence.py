"""Exercise a saved label, binding and current label enrichment with synthetic data."""

from hashlib import sha256
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError
from test_audit_prime_meal_plan import DAY, PRIVATE, VERSION_ID, composition, detail, export, link, nutrient, plan_document, record


MEAL = "fixture-meal"
PACKAGE = "fixture-package"
LABEL_URL = "https://example.test/fixture/ordinary-label"
ORIGINAL_TIME = DAY + "T00:05:00.654321+02:00"
CONFIRMED_UTC = "2026-10-31T22:05:00.654321Z"


def encoded(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def digest(value):
    return sha256(encoded(value).encode()).hexdigest()


def fixture(*, with_protein_zero=False):
    raw = [DAY, "", "", PRIVATE, "150 г", "225.0", "0.0" if with_protein_zero else "", "", "14.25", "", ""]
    revision = digest([raw, True])
    selection = {"target_revision": revision, "identity_basis": "Exact test label", "product_state": "as_sold",
                 "preparation": "", "amount_unit": "g", "amount_min": 150.0, "amount_max": 150.0}
    scope = {"product_state": "as_sold", "preparation": "", "basis_unit": "g", "basis_amount": 100.0}
    estimates, claims, links = [], [], []
    source_points = [("energy", "kcal", 150, 225), ("iodine", "mcg", 40, 60), ("fiber", "g", 0, 0),
                     ("carbohydrates", "g", 9.5, 14.25)]
    if with_protein_zero:
        source_points.append(("protein", "g", 0, 0))
    for code, unit, value, serving in source_points:
        claim_id = f"claim:{code}"
        identity = {"nutrient_code": code, "unit": unit}
        closed = {"lower_open": False, "upper_open": False}
        claims.append({"id": claim_id, "claim_key": digest([code, unit, value]), "profile_version_id": PACKAGE,
                       "superseded_by": None, "payload_json": encoded({
            "original": {**identity, **scope, "kind": "amount", "note": "", "evidence_ids": ["label"], "value": value},
            "normalized": {**identity, **scope, **closed, "status": "numeric", "value_min": value, "value_max": value},
        })})
        links.append({"claim_id": claim_id, "evidence_id": "label"})
        observation = digest([claim_id])
        estimates.append({**identity, **closed, "source_kind": "packaging", "source_reference": PACKAGE,
                          "packaging_version_id": PACKAGE, "complete": True,
                          "status": "label", "value_min": serving, "value_max": serving, "claim_ids": [claim_id],
                          "evidence_ids": ["label"], "secondary_representations": [], "observation_id": "packaging:" + observation})
    label = {"public_url": LABEL_URL, "content_kind": "quote", "content_sha256": None, "quote": "Synthetic label",
             "context": "", "side": "nutrition", "source_kind": "manufacturer", "source_revision": ""}
    label["quote_sha256"] = digest([label["quote"], label["context"]])
    evidence_key = digest({key: label.get(key) for key in ("content_kind", "content_sha256", "quote_sha256", "side", "crop",
                                                          "quote", "context", "public_url")})
    version_payload = {"version_key": "fixture", "package_amount": None, "package_unit": "", "market": "",
                       "identity_basis": "Synthetic label", "product_identity": digest(["synthetic product"])}
    version = {"id": PACKAGE, "product_id": "product:fixture", "profile_version_id": PACKAGE}
    version_revision = digest([
        {**version_payload, **version}, [["label", evidence_key]],
        sorted([row["id"], row["claim_key"], row["superseded_by"], row["payload_json"]] for row in claims),
        sorted([row["claim_id"], row["evidence_id"]] for row in links),
    ])
    for estimate in estimates:
        estimate["packaging_revision"] = version_revision
    source = export([dict(record(MEAL), source="native", raw_json=encoded(raw))],
                    [detail(MEAL, portion="150 г", calories=225, carbs_g=14.25, protein_g=0 if with_protein_zero else None)],
                    enrichments=[{**link("enrichment", MEAL), "source_kind": "packaging", "source_id": PACKAGE,
                                  "record_revision": revision, "portion_unit": "g", "mass_min_g": 150, "mass_max_g": 150,
                                  "estimates_json": encoded(estimates)}])
    source["tables"].update({
        "packaging_bindings": [{"target_kind": "record", "target_id": MEAL, "version_id": PACKAGE, "payload_json": encoded(selection)}],
        "packaging_versions": [{**version, "payload_json": encoded(version_payload)}],
        "packaging_claims": claims,
        "packaging_evidence": [{"id": "label", "version_id": PACKAGE, "payload_json": encoded(label), "evidence_key": evidence_key}],
        "packaging_claim_evidence": links,
    })
    target = composition(nutrient("energy", 150_000, "kcal"), nutrient("iodine", 40_000, "ug"),
                         nutrient("fiber", 0), nutrient("carbohydrate", 9500))
    target["source_url"] = LABEL_URL
    if with_protein_zero:
        target["nutrients"].append(nutrient("protein", 0))
    return source, target


def update_embedded(row, column, values, index=None):
    data = json.loads(row[column])
    item = data if index is None else data[index]
    item.update(values)
    row[column] = encoded(data)


def timed_fixture(*, original=ORIGINAL_TIME, suffix=". Отчёты PRIME: Москва.", clock="01:05", with_protein_zero=False):
    source, target = fixture(with_protein_zero=with_protein_zero)
    tables = source["tables"]
    tables["meal_time_evidence"] = []
    row = tables["records"][0]
    raw = json.loads(row["raw_json"])
    note = "Время явно указано; исходная метка " + original + suffix
    raw[1], raw[10] = clock, note
    row.update(raw_date=DAY, raw_json=encoded(raw))
    tables["meal_records"][0].update(meal_time=clock, note=note)
    revision = digest([raw, True])
    update_embedded(tables["packaging_bindings"][0], "payload_json", {"target_revision": revision})
    tables["nutrition_meal_enrichments"][0]["record_revision"] = revision
    return source, target


class MealPackagingEvidenceTests(unittest.TestCase):
    def assert_excluded(self, source, target, reason="unsupported_nutrients"):
        report, candidates = plan_document(source, composition_versions={MEAL: target})
        self.assertEqual(candidates, [])
        self.assertEqual(report["excluded"][reason], 1)

    def test_exact_pinned_label_carries_iodine_zero_and_unknown(self):
        source, target = fixture()
        report, candidates = plan_document(source, composition_versions={MEAL: target})
        self.assertEqual(candidates, [{
            "body": {"name": PRIVATE, "date": DAY, "grams": 150, "composition_version_id": VERSION_ID},
            "idempotency_key": "prime-meal-" + sha256(MEAL.encode()).hexdigest(), "expected_protein_mg": None,
        }])
        self.assertEqual(report["days"][DAY], {"meal_count": 1, "meals_with_protein": 0, "known_protein_mg": None})
        self.assertEqual(plan_document(source)[1], [])

        equivalent = {**target["nutrients"][1], "amount_milli": 40, "unit": "mg"}
        target["nutrients"][1] = equivalent
        self.assertEqual(plan_document(source, composition_versions={MEAL: target}), (report, candidates))

    def test_rejects_any_changed_or_unproven_target_point(self):
        for value in (nutrient("iodine", 41_000, "ug"), nutrient("iodine", 40_000, "mg"),
                      nutrient("iodine", 40_000, "mcg"), {**nutrient("iodine", 40_000, "ug"), "extra": True},
                      {**nutrient("iodine", 40_000, "ug"), "source_url": "https://example.test/another-label"}):
            with self.subTest(value=value):
                source, target = fixture()
                target["nutrients"][1] = value
                self.assert_excluded(source, target)
        for change in (lambda target: target["nutrients"].append(nutrient("iron", 0)),
                       lambda target: target["nutrients"].pop(2),
                       lambda target: target.update(source_url="https://example.test/another-label"),
                       lambda target: target.update(recorded_at="invalid")):
            source, target = fixture()
            change(target)
            self.assert_excluded(source, target)

    def test_exact_label_protein_cannot_round_a_positive_point_to_zero(self):
        source, target = fixture(with_protein_zero=True)
        _, candidates = plan_document(source, composition_versions={MEAL: target})
        self.assertEqual(candidates[0]["expected_protein_mg"], 0)
        target["nutrients"][-1] = nutrient("protein", 400, "mg")
        self.assert_excluded(source, target)

    def test_rejects_missing_stale_or_alternate_source_evidence(self):
        for table in ("packaging_bindings", "packaging_versions", "packaging_claims", "packaging_evidence",
                      "packaging_claim_evidence", "nutrition_meal_enrichments"):
            with self.subTest(table=table):
                source, target = fixture()
                source["tables"][table].clear()
                self.assert_excluded(source, target)

        for change in ({"target_revision": "b" * 64}, {"amount_min": 149}, {"amount_unit": "ml"},
                       {"product_state": "prepared"}, {"extra": True}):
            source, target = fixture()
            update_embedded(source["tables"]["packaging_bindings"][0], "payload_json", change)
            self.assert_excluded(source, target)
        for change in ({"value_min": 59}, {"value_max": None}, {"upper_open": True}, {"status": "owner_estimate"},
                       {"status": "conflicting_sources"}, {"complete": False}, {"source_conflict": True},
                       {"secondary_representations": ["alternate"]}):
            source, target = fixture()
            update_embedded(source["tables"]["nutrition_meal_enrichments"][0], "estimates_json", change, index=1)
            self.assert_excluded(source, target)

    def test_refuses_stale_label_after_raw_or_active_claim_changes(self):
        source, target = fixture()
        row = source["tables"]["records"][0]
        raw = json.loads(row["raw_json"])
        raw[10] = "Changed after the binding"
        row["raw_json"] = encoded(raw)
        self.assert_excluded(source, target)

        source, target = fixture()
        claim = source["tables"]["packaging_claims"][1]
        payload = json.loads(claim["payload_json"])
        payload["original"]["value"] = 41
        payload["normalized"].update(value_min=41, value_max=41)
        claim["payload_json"] = encoded(payload)
        self.assert_excluded(source, target)

        source, target = fixture()
        row = source["tables"]["nutrition_meal_enrichments"][0]
        estimates = json.loads(row["estimates_json"])
        for estimate in estimates:
            estimate["packaging_revision"] = "0" * 64
        row["estimates_json"] = encoded(estimates)
        self.assert_excluded(source, target)

        source, target = fixture()
        target["source_url"] = "https://example.test/changed-label"
        update_embedded(source["tables"]["packaging_evidence"][0], "payload_json", {"public_url": target["source_url"]})
        self.assert_excluded(source, target)

        for field in ("payload_json", "superseded_by"):
            source, target = fixture()
            source["tables"]["packaging_claims"][0][field] = 0.125
            self.assert_excluded(source, target)

    def test_refuses_sheet_projection_and_time_even_when_label_is_current(self):
        source, target = fixture()
        source["tables"]["records"][0]["source"] = "sheets"
        self.assert_excluded(source, target)

        source, target = fixture()
        row = source["tables"]["records"][0]
        raw = json.loads(row["raw_json"])
        raw[1] = "10:05"
        row["raw_json"] = encoded(raw)
        revision = digest([raw, True])
        update_embedded(source["tables"]["packaging_bindings"][0], "payload_json", {"target_revision": revision})
        source["tables"]["nutrition_meal_enrichments"][0]["record_revision"] = revision
        self.assert_excluded(source, target)

        source, target = fixture()
        source["tables"]["meal_time_evidence"] = [{"record_id": MEAL}]
        self.assert_excluded(source, target)

    def test_rejects_linked_meal_even_with_complete_evidence(self):
        source, target = fixture()
        source["tables"]["nutrition_consumptions"] = [link("consumption", MEAL)]
        self.assert_excluded(source, target, "linked_consumption")

    def test_purchase_binding_without_a_meal_binding_keeps_plain_plan(self):
        source = export([record(MEAL)], [detail(MEAL, protein_g=1)])
        expected = plan_document(source)
        source["tables"]["packaging_bindings"] = [{"target_kind": "purchase_item", "target_id": "1", "version_id": PACKAGE}]
        self.assertEqual(plan_document(source), expected)


class TimedMealPackagingTests(unittest.TestCase):
    def test_exact_pinned_label_keeps_original_offset_and_moscow_day(self):
        for suffix in (". Часовой пояс отчётов – Москва.", ". Отчёты PRIME: Москва."):
            with self.subTest(suffix=suffix):
                source, target = timed_fixture(suffix=suffix, with_protein_zero=True)
                options = {"composition_versions": {MEAL: target}}
                self.assertEqual(plan_document(source, **options)[1], [])
                report, candidates = plan_document(source, **options, confirmed_consumed_at=CONFIRMED_UTC)
                self.assertEqual(candidates, [{
                    "body": {"name": PRIVATE, "date": DAY, "grams": 150, "composition_version_id": VERSION_ID,
                             "consumed_at": ORIGINAL_TIME},
                    "idempotency_key": "prime-meal-" + sha256(MEAL.encode()).hexdigest(), "expected_protein_mg": 0,
                }])
                self.assertEqual(report["days"][DAY], {"meal_count": 1, "meals_with_protein": 1, "known_protein_mg": 0})
                self.assertEqual(plan_document(source, **options, confirmed_consumed_at=ORIGINAL_TIME), (report, candidates))

    def test_explicit_note_only_in_projection_still_blocks_date_only_import(self):
        source, target = fixture()
        source["tables"]["meal_records"][0]["note"] = (
            "Время явно указано; исходная метка " + ORIGINAL_TIME + ". Отчёты PRIME: Москва."
        )
        report, candidates = plan_document(source, composition_versions={MEAL: target})
        self.assertEqual((candidates, report["excluded"]["unsupported_nutrients"]), ([], 1))

    def test_disagreeing_or_inexact_time_does_not_fall_back_to_date_only(self):
        for confirmed in ("2026-10-31T22:05:00.654322Z", "2026-10-30T22:05:00.654321Z"):
            source, target = timed_fixture()
            report, candidates = plan_document(source, composition_versions={MEAL: target}, confirmed_consumed_at=confirmed)
            self.assertEqual((candidates, report["excluded"]["unsupported_nutrients"]), ([], 1))

        variants = [fixture(), timed_fixture(original=ORIGINAL_TIME.replace("654321", "6543211")),
                    timed_fixture(original=CONFIRMED_UTC.replace("Z", "-00:00")), timed_fixture(clock="00:05"),
                    timed_fixture(suffix=". Время оценено.")]
        variants[0][0]["tables"]["meal_time_evidence"] = []
        for table, field, value in (("meal_records", "note", "Не та заметка"), ("meal_records", "meal_time", "01:06"),
                                    ("records", "raw_date", "2026-10-31"), ("records", "source", "sheets")):
            source, target = timed_fixture()
            source["tables"][table][0][field] = value
            variants.append((source, target))
        for table, record_id in (("meal_time_evidence", MEAL), ("meal_time_evidence", "orphan"),
                                 ("nutrition_wake_assignments", MEAL)):
            source, target = timed_fixture()
            source["tables"][table] = [{"record_id": record_id}]
            variants.append((source, target))
        for index, (source, target) in enumerate(variants):
            with self.subTest(index=index):
                report, candidates = plan_document(source, composition_versions={MEAL: target}, confirmed_consumed_at=CONFIRMED_UTC)
                self.assertEqual((candidates, report["excluded"]["unsupported_nutrients"]), ([], 1))

    def test_requires_exact_opt_in_timestamp_complete_time_table_and_one_meal(self):
        source, target = timed_fixture()
        for value in ("2026-10-31T22:05:00.6543211Z", "2026-10-31T22:05:00.654321", "2026-10-31T22:05:00.654321-00:00",
                      "9999-12-30T22:05:00Z"):
            with self.subTest(value=value), self.assertRaises(AuditError):
                plan_document(source, composition_versions={MEAL: target}, confirmed_consumed_at=value)
        for extra in (MEAL, "unrelated-meal"):
            source, target = timed_fixture()
            source["tables"]["records"].append(record(extra))
            source["tables"]["meal_records"].append(detail(extra))
            with self.subTest(extra=extra), self.assertRaises(AuditError):
                plan_document(source, composition_versions={MEAL: target}, confirmed_consumed_at=CONFIRMED_UTC)
        source, target = timed_fixture()
        del source["tables"]["meal_time_evidence"]
        with self.assertRaisesRegex(AuditError, "meal_time_evidence"):
            plan_document(source, composition_versions={MEAL: target}, confirmed_consumed_at=CONFIRMED_UTC)

        plain = export([record(MEAL)], [detail(MEAL, protein_g=1)])
        plain["tables"]["meal_time_evidence"] = []
        self.assertEqual(len(plan_document(plain)[1]), 1)
        self.assertEqual(plan_document(plain, confirmed_consumed_at=CONFIRMED_UTC)[1], [])

    def test_cli_prints_only_aggregates_for_opted_in_timed_meal(self):
        source, target = timed_fixture()
        with TemporaryDirectory() as directory:
            path = Path(directory) / "export.json"
            mapping = Path(directory) / "versions.json"
            path.write_text(encoded(source), encoding="utf-8")
            mapping.write_text(encoded({MEAL: target}), encoding="utf-8")
            command = [sys.executable, Path(__file__).with_name("plan_prime_meals.py"), path,
                       "--composition-versions", mapping, "--confirmed-consumed-at"]
            completed = subprocess.run(command + [CONFIRMED_UTC], capture_output=True, text=True, timeout=5)
            self.assertEqual(completed.returncode, 0, completed.stderr)
            self.assertEqual(json.loads(completed.stdout)["candidate_meals"], 1)
            refused = subprocess.run(command + ["private-invalid-timestamp"], capture_output=True, text=True, timeout=5)
            self.assertEqual((refused.returncode, refused.stdout), (1, ""))
            for value in (PRIVATE, MEAL, VERSION_ID, ORIGINAL_TIME, CONFIRMED_UTC, "private-invalid-timestamp"):
                self.assertNotIn(value, completed.stdout + completed.stderr + refused.stderr)
