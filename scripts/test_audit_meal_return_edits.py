"""Verify a local replay plan for a meal correction and a different meal deletion."""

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
from plan_meal_return_edits import plan
from plan_portion_return import plan as plan_correction


DAY = "2026-11-07"
CORRECTED_ID = "12345678-1234-4abc-8def-123456789abc"
DELETED_ID = "22345678-1234-4abc-8def-123456789abc"
CORRECTION_TARGET = "native:synthetic-yogurt"
DELETION_TARGET = "native:synthetic-vegetables"


def capture(meal, target_id):
    old_protein = meal["protein_mg"]
    raw = [
        DAY, "12:00", "", meal["name"], f"{meal['grams']} г", "", "" if old_protein is None else str(old_protein / 1000),
        "", "", "", "Вымышленная заметка",
    ]
    revision = raw_revision(raw)
    return {
        "checkpoint": {"source_meal_id": meal["id"], "destination_record_id": target_id, "destination_revision": revision},
        "destination": {
            "id": target_id, "kind": "meal", "source": "native", "active": True, "consumption_id": None,
            "revision": revision, "raw": raw,
        },
    }


def raw_revision(raw):
    return sha256(json.dumps([raw, True], ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()


def fixture(deletion_first=False, split=True):
    unchanged = {"id": "unchanged", "details": {"known": True}}
    original = {
        "id": CORRECTED_ID, "name": "Вымышленный йогурт", "date": DAY, "recorded_at": DAY + "T08:00:00Z",
        "grams": 135, "revision": 2, "protein_mg_per_100g": 2537, "protein_mg": 3425,
    }
    deleted = {
        **original, "id": DELETED_ID, "name": "Вымышленный салат", "grams": 82,
        "revision": 1, "protein_mg_per_100g": None, "protein_mg": None,
    }
    corrected = {**original, "grams": 110, "revision": 3, "protein_mg": 2791}
    events = [{"kind": "upsert", "meal_id": CORRECTED_ID, "meal": deepcopy(corrected)},
              {"kind": "delete", "meal_id": DELETED_ID}]
    if deletion_first:
        events.reverse()
    for cursor, event in enumerate(events, 41):
        event["cursor"] = str(cursor)
    if split:
        pages = [
            {"cursor": "41", "has_more": True, "changes": [events[0]]},
            {"cursor": "42", "has_more": False, "changes": [events[1]]},
        ]
    else:
        pages = [{"cursor": "42", "has_more": False, "changes": events}]
    return {
        "before": {"cursor": "40", "meals": [unchanged, deleted, original]},
        "after": {"cursor": "42", "meals": [corrected, deepcopy(unchanged)]},
        "change_pages": pages,
        "correction": {
            **capture(original, CORRECTION_TARGET), "correction_request": {"grams": 110, "revision": 2},
            "stock_before": {"status": "not_requested"}, "stock_after": {"status": "not_requested"},
        },
        "deletion": {
            **capture(deleted, DELETION_TARGET), "delete_revision": 1, "stock_before": {"status": "not_requested"},
        },
    }


class MealReturnEditsTests(unittest.TestCase):
    def test_plans_both_orders_with_the_same_commands_as_single_replay(self):
        for deletion_first in (False, True):
            for split in (False, True):
                with self.subTest(deletion_first=deletion_first, split=split):
                    packet = fixture(deletion_first, split)
                    original = deepcopy(packet)
                    report, commands = plan(packet)
                    self.assertEqual(report, {
                        "schema_version": 1, "cursor_advance": 2, "unchanged_meals": 1,
                        "corrected_meals": 1, "deleted_meals": 1,
                    })
                    correct_cursor, delete_cursor = ("42", "41") if deletion_first else ("41", "42")
                    _, corrected = plan_correction({
                        **packet["correction"],
                        "before": {"cursor": str(int(correct_cursor) - 1), "meals": [packet["before"]["meals"][2]]},
                        "after": {"cursor": correct_cursor, "meals": [packet["after"]["meals"][0]]},
                    })
                    delete_page = {"cursor": delete_cursor, "has_more": False,
                                   "changes": [{"cursor": delete_cursor, "meal_id": DELETED_ID, "kind": "delete"}]}
                    _, deleted = plan_deletion({
                        **packet["deletion"], "changes": delete_page,
                        "before": {"cursor": str(int(delete_cursor) - 1), "meals": [packet["before"]["meals"][1]]},
                        "after": {"cursor": delete_cursor, "meals": []},
                    })
                    expected = [{"operation": "correct_portion", **corrected}, {"operation": "hide_meal", **deleted}]
                    self.assertEqual(commands, expected[::-1] if deletion_first else expected)
                    self.assertEqual(plan(deepcopy(packet)), (report, commands))
                    self.assertEqual(packet, original)

    def test_rejects_missing_and_corrupt_pages(self):
        packet = fixture()
        packet["change_pages"].pop()
        packet["change_pages"][0]["has_more"] = False
        with self.assertRaises(AuditError):
            plan(packet)
        for field, value in (("has_more", 1), ("cursor", "041"), ("changes", [])):
            packet = fixture()
            packet["change_pages"][0][field] = value
            with self.subTest(field=field), self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        packet["change_pages"].reverse()
        with self.assertRaises(AuditError):
            plan(packet)

    def test_rejects_duplicate_wrong_and_malformed_journal_events(self):
        for fields in ({"meal_id": CORRECTED_ID}, {"meal": None}, {"kind": "upsert"}, {"cursor": 42}, {"cursor": "041"}):
            packet = fixture()
            packet["change_pages"][1]["changes"][0].update(fields)
            with self.subTest(fields=fields), self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        second_page = packet["change_pages"][1]
        second_page["changes"][0] = {**packet["change_pages"][0]["changes"][0], "cursor": "42"}
        with self.assertRaises(AuditError):
            plan(packet)
        packet = fixture()
        packet["change_pages"][0]["changes"][0]["meal"]["id"] = DELETED_ID
        with self.assertRaises(AuditError):
            plan(packet)

    def test_rejects_snapshot_drift_and_unproven_operations(self):
        for mutate in (
            lambda packet: packet["after"].update(cursor="43"),
            lambda packet: packet["after"]["meals"][1]["details"].update(known=1),
            lambda packet: packet["after"]["meals"][0].update(grams=111),
            lambda packet: packet["after"]["meals"].append(deepcopy(packet["before"]["meals"][1])),
            lambda packet: packet["before"]["meals"].pop(1),
            lambda packet: packet["deletion"].update(delete_revision=2),
            lambda packet: packet["correction"]["correction_request"].update(voice_transcript="Вымышленная запись"),
            lambda packet: packet["correction"].update(stock_after={"status": "pending"}),
        ):
            packet = fixture()
            mutate(packet)
            with self.assertRaises(AuditError):
                plan(packet)

    def test_rejects_the_same_source_or_destination_id_for_both_operations(self):
        packet = fixture()
        packet["deletion"]["checkpoint"]["source_meal_id"] = CORRECTED_ID
        with self.assertRaisesRegex(AuditError, "разным исходным"):
            plan(packet)
        packet = fixture()
        packet["deletion"] = {**packet["deletion"], **capture(packet["before"]["meals"][1], CORRECTION_TARGET)}
        with self.assertRaisesRegex(AuditError, "разным записям назначения"):
            plan(packet)

    def test_rejects_stale_destination_and_fresh_replan_after_partial_application(self):
        packet = fixture()
        destination = packet["deletion"]["destination"]
        destination["raw"][-1] = "Новая заметка"
        destination["revision"] = raw_revision(destination["raw"])
        with self.assertRaisesRegex(AuditError, "изменилась после контрольной точки"):
            plan(packet)
        packet = fixture()
        packet["correction"].update(capture(packet["after"]["meals"][0], CORRECTION_TARGET))
        with self.assertRaisesRegex(AuditError, "расходятся с исходным снимком"):
            plan(packet)
        packet = fixture(deletion_first=True)
        packet["deletion"]["destination"]["active"] = False
        with self.assertRaisesRegex(AuditError, "активная запись питания"):
            plan(packet)

    def test_cli_emits_aggregates_only_and_leaves_evidence_unchanged(self):
        packet = fixture()
        report, commands = plan(packet)
        with TemporaryDirectory() as directory:
            path = Path(directory) / "edits.json"
            cli = [sys.executable, str(Path(__file__).with_name("plan_meal_return_edits.py")), str(path)]
            for valid in (True, False):
                if not valid:
                    packet["deletion"]["destination"]["id"] += "invalid"
                payload = json.dumps(packet).encode()
                path.write_bytes(payload)
                result = subprocess.run(cli, capture_output=True, text=True, timeout=10)
                self.assertEqual(path.read_bytes(), payload)
                if valid:
                    self.assertEqual((result.returncode, result.stderr), (0, ""))
                    self.assertEqual(json.loads(result.stdout), report)
                else:
                    self.assertEqual((result.returncode, result.stdout), (1, ""))
                    self.assertTrue(result.stderr)
                for private in (DAY, CORRECTED_ID, DELETED_ID, CORRECTION_TARGET, DELETION_TARGET, "Вымышленный",
                                *(command["idempotency_key"] for command in commands)):
                    self.assertNotIn(private, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
