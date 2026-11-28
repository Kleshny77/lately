"""Verify a local replay plan for three events on one meal."""

from copy import deepcopy
from hashlib import sha256
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError
from plan_meal_deletion_return import plan as plan_deletion
from plan_meal_return_sequence import plan
from plan_portion_return import plan as plan_correction


MEAL_ID = "12345678-1234-4abc-8def-123456789abc"
NAME = "Вымышленный йогурт"
DAY = "2026-11-07"


def fixture():
    create = {"name": NAME, "date": DAY, "grams": 135, "protein_mg_per_100g": 2537}
    created = {
        **create, "id": MEAL_ID, "recorded_at": DAY + "T08:00:01.003Z", "revision": 1, "protein_mg": 3425,
    }
    corrected = {**created, "grams": 110, "revision": 2, "protein_mg": 2791}
    previous = {"id": "previous", "nested": {"is_known": True, "value": 0}}
    return {
        "before": {"cursor": "40", "meals": [deepcopy(previous)]},
        "after_create": {"cursor": "41", "meals": [deepcopy(previous), created]},
        "after_correction": {"cursor": "42", "meals": [deepcopy(previous), corrected]},
        "after_delete": {"cursor": "43", "meals": [deepcopy(previous)]},
        "created_meal_id": MEAL_ID,
        "create_request": create,
        "correction_request": {"revision": 1, "grams": 110},
        "delete_revision": 2,
        "delete_changes": {
            "cursor": "43", "changes": [{"cursor": "43", "meal_id": MEAL_ID, "kind": "delete"}], "has_more": False,
        },
        "stock_after_create": {"status": "not_requested"},
        "stock_after_correction": {"status": "not_requested"},
    }


def capture(grams, protein):
    target_id = "native:synthetic-history"
    raw = [DAY, "11:00", "", NAME, f"{grams} г", "", protein, "", "", "", "Тестовая заметка"]
    revision = sha256(json.dumps([raw, True], ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()
    return {
        "checkpoint": {"source_meal_id": MEAL_ID, "destination_record_id": target_id, "destination_revision": revision},
        "destination": {
            "id": target_id, "revision": revision, "kind": "meal", "source": "native", "active": True,
            "consumption_id": None, "raw": raw,
        },
    }


class MealReturnSequenceTests(unittest.TestCase):
    def test_returns_three_composable_steps_without_destination_placeholders(self):
        packet = fixture()
        original = deepcopy(packet)
        report, replay = plan(packet)
        self.assertEqual(report, {
            "schema_version": 1, "cursor_advance": 3, "unchanged_meals": 1,
            "created_meals": 1, "corrected_meals": 1, "deleted_meals": 1,
            "created_grams": 135, "corrected_grams": 110, "created_protein_mg": 3425, "corrected_protein_mg": 2791,
        })
        self.assertEqual(replay["create"]["body"], {
            "date": DAY, "fields": {"food": NAME, "portion": "135 г", "protein_g": 3.425},
        })
        correction_packet = replay["correction_packet"]
        deletion_packet = replay["deletion_packet"]
        self.assertEqual(set(correction_packet), {"before", "after", "correction_request", "stock_before", "stock_after"})
        self.assertEqual(set(deletion_packet), {"before", "after", "changes", "delete_revision", "stock_before"})
        _, correction = plan_correction({**correction_packet, **capture(135, "3.425")})
        _, deletion = plan_deletion({**deletion_packet, **capture(110, "2.791")})
        self.assertEqual(correction["body"]["fields"], {"portion": "110 г", "protein_g": 2.791})
        self.assertIs(deletion["body"]["active"], False)
        self.assertEqual(correction["body"]["record_id"], deletion["body"]["record_id"])
        self.assertNotEqual(correction["body"]["revision"], deletion["body"]["revision"])
        self.assertEqual(len({step["idempotency_key"] for step in (replay["create"], correction, deletion)}), 3)
        self.assertEqual(plan(deepcopy(packet)), (report, replay))
        self.assertEqual(packet, original)

    def test_distinguishes_unknown_protein_from_explicit_zero(self):
        for protein in (None, 0):
            packet = fixture()
            packet["create_request"]["protein_mg_per_100g"] = protein
            for stage in ("after_create", "after_correction"):
                packet[stage]["meals"][1].update(protein_mg=protein, protein_mg_per_100g=protein)
            with self.subTest(protein=protein):
                report, replay = plan(packet)
                self.assertEqual((report["created_protein_mg"], report["corrected_protein_mg"]), (protein, protein))
                self.assertEqual("protein_g" in replay["create"]["body"]["fields"], protein is not None)

    def test_rejects_missing_reordered_and_nonconsecutive_steps(self):
        for stage in ("before", "after_create", "after_correction", "after_delete"):
            with self.subTest(missing=stage), self.assertRaises(AuditError):
                packet = fixture()
                del packet[stage]
                plan(packet)
            with self.subTest(drift=stage), self.assertRaises(AuditError):
                packet = fixture()
                packet[stage]["cursor"] = str(int(packet[stage]["cursor"]) + 2)
                plan(packet)
        packet = fixture()
        packet["after_create"], packet["after_correction"] = packet["after_correction"], packet["after_create"]
        with self.assertRaises(AuditError):
            plan(packet)

    def test_rejects_post_edit_of_another_record_even_if_undone_later(self):
        for stage in ("after_create", "after_correction", "after_delete"):
            packet = fixture()
            packet[stage]["meals"][0]["nested"]["is_known"] = 1
            with self.subTest(stage=stage), self.assertRaises(AuditError):
                plan(packet)

    def test_requires_stock_evidence_and_the_exact_complete_delete_page(self):
        for field, replacement in (
            ("stock_after_create", {"status": "pending"}), ("stock_after_correction", None),
            ("delete_revision", 1), ("delete_changes", {"changes": [], "has_more": False, "cursor": "43"}),
        ):
            with self.subTest(field=field), self.assertRaises(AuditError):
                plan({**fixture(), field: replacement})
        packet = fixture()
        packet["delete_changes"]["changes"][0]["meal_id"] = "different"
        with self.assertRaises(AuditError):
            plan(packet)

    def test_rejects_non_simple_commands_and_a_no_op_correction(self):
        packet = fixture()
        packet["create_request"]["voice_transcript"] = "Тестовый текст"
        with self.assertRaises(AuditError):
            plan(packet)
        packet = fixture()
        packet["correction_request"]["grams"] = 135
        packet["after_correction"]["meals"][1].update(grams=135, protein_mg=3425)
        with self.assertRaises(AuditError):
            plan(packet)

    def test_cli_leaves_packet_unchanged_and_prints_aggregates(self):
        packet = fixture()
        with TemporaryDirectory() as directory:
            path = Path(directory) / "sequence.json"
            payload = json.dumps(packet).encode()
            path.write_bytes(payload)
            result = subprocess.run(
                [sys.executable, str(Path(__file__).with_name("plan_meal_return_sequence.py")), str(path)],
                capture_output=True, text=True, check=True,
            )
            self.assertEqual(result.stderr, "")
            self.assertEqual(json.loads(result.stdout), plan(packet)[0])
            self.assertNotIn(MEAL_ID, result.stdout)
            self.assertNotIn(NAME, result.stdout)
            self.assertEqual(path.read_bytes(), payload)


if __name__ == "__main__":
    unittest.main()
