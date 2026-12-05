"""Exercise a saved label, binding and current label enrichment with synthetic data."""

from hashlib import sha256
import json
import unittest

from test_audit_prime_meal_plan import DAY, PRIVATE, VERSION_ID, composition, detail, export, link, nutrient, plan_document, record


MEAL = "fixture-meal"
PACKAGE = "fixture-package"
LABEL_URL = "https://example.test/fixture/ordinary-label"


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
