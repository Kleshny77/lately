"""Verify a local replay plan for three independent meal operations."""

from copy import deepcopy
from itertools import permutations
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError
from plan_meal_deletion_return import plan as plan_deletion
from plan_meal_return import UnsupportedMealTimeError, plan as plan_creation
from plan_meal_return_mixed import plan
from plan_portion_return import plan as plan_correction
from test_audit_meal_return_edits import CORRECTED_ID, DAY, DELETED_ID, fixture as edits_fixture


CREATED_ID = "32345678-1234-4abc-8def-123456789abc"
CREATED_NAME = "Вымышленное яблоко"
OPERATIONS = ("create_meal", "correct_portion", "hide_meal")


def fixture(order=OPERATIONS, split=True):
    packet = edits_fixture(split=False)
    edit, deletion = packet["change_pages"][0]["changes"]
    request = {"name": CREATED_NAME, "date": DAY, "grams": 180, "protein_mg_per_100g": 0}
    created = {
        **request, "id": CREATED_ID, "recorded_at": DAY + "T08:10:00Z", "revision": 1, "protein_mg": 0,
    }
    events = dict(zip(OPERATIONS, [
        {"kind": "upsert", "meal_id": CREATED_ID, "meal": deepcopy(created)}, edit, deletion,
    ]))
    ordered = [events[operation] for operation in order]
    for cursor, event in enumerate(ordered, 41):
        event["cursor"] = str(cursor)
    if split:
        packet["change_pages"] = [
            {"cursor": "42", "has_more": True, "changes": ordered[:2]},
            {"cursor": "43", "has_more": False, "changes": ordered[2:]},
        ]
    else:
        packet["change_pages"] = [{"cursor": "43", "has_more": False, "changes": ordered}]
    packet["creations"] = {CREATED_ID: {"create_request": request, "stock_state": {"status": "not_requested"}}}
    packet["after"]["cursor"] = "43"
    packet["after"]["meals"].insert(0, created)
    return packet


def original_commands(packet):
    before = {meal["id"]: meal for meal in packet["before"]["meals"]}
    events = {event["meal_id"]: event for page in packet["change_pages"] for event in page["changes"]}
    creation, correction, deletion = (events[identifier] for identifier in (CREATED_ID, CORRECTED_ID, DELETED_ID))

    def frame(event, meals, *, previous=False):
        cursor = str(int(event["cursor"]) - 1) if previous else event["cursor"]
        return {"cursor": cursor, "meals": meals}

    _, create = plan_creation({
        **packet["creations"][CREATED_ID], "created_meal_id": CREATED_ID,
        "before": frame(creation, [], previous=True), "after": frame(creation, [creation["meal"]]),
    })
    _, correct = plan_correction({
        **packet["correction"],
        "before": frame(correction, [before[CORRECTED_ID]], previous=True),
        "after": frame(correction, [correction["meal"]]),
    })
    _, hide = plan_deletion({
        **packet["deletion"],
        "before": frame(deletion, [before[DELETED_ID]], previous=True), "after": frame(deletion, []),
        "changes": {"cursor": deletion["cursor"], "has_more": False, "changes": [deletion]},
    })
    return {operation: {"operation": operation, **command}
            for operation, command in zip(OPERATIONS, (create, correct, hide))}


class MealReturnMixedTests(unittest.TestCase):
    def test_all_orders_on_one_or_two_pages_match_individual_commands(self):
        for order in permutations(OPERATIONS):
            for split in (False, True):
                packet = fixture(order, split)
                original = deepcopy(packet)
                expected = original_commands(packet)
                with self.subTest(order=order, split=split):
                    report, commands = plan(packet)
                    self.assertEqual(report, {
                        "schema_version": 1, "cursor_advance": 3, "unchanged_meals": 1,
                        "created_meals": 1, "corrected_meals": 1, "deleted_meals": 1,
                    })
                    self.assertEqual(commands, [expected[operation] for operation in order])
                    self.assertEqual(len({command["idempotency_key"] for command in commands}), 3)
                    self.assertEqual(plan(deepcopy(packet)), (report, commands))
                    self.assertEqual(packet, original)

    def test_archive_rejects_timed_creation_even_when_it_is_last(self):
        packet = fixture(("correct_portion", "hide_meal", "create_meal"))
        packet["creations"][CREATED_ID]["create_request"]["consumed_at"] = DAY + "T01:05:00+03:00"
        instant = "2026-11-06T22:05:00Z"
        packet["change_pages"][-1]["changes"][-1]["meal"]["consumed_at"] = instant
        packet["after"]["meals"][0]["consumed_at"] = instant
        with self.assertRaises(UnsupportedMealTimeError):
            plan(packet)

    def test_rejects_missing_pages_duplicates_bad_cursors_and_unexpected_events(self):
        for change in (
            lambda packet: packet["change_pages"].pop(),
            lambda packet: packet["change_pages"][1].update(has_more=True),
            lambda packet: packet["change_pages"][0].update(cursor="43"),
            lambda packet: packet["change_pages"][1]["changes"][0].update(cursor="42"),
            lambda packet: packet["change_pages"][1]["changes"][0].update(meal_id="unchanged"),
            lambda packet: packet["change_pages"][0]["changes"][0].update(kind="delete"),
        ):
            packet = fixture()
            change(packet)
            with self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        packet["change_pages"][0]["changes"][1] = {**packet["change_pages"][0]["changes"][0], "cursor": "42"}
        with self.assertRaisesRegex(AuditError, "одно ожидаемое событие"):
            plan(packet)

    def test_requires_distinct_source_and_destination_records(self):
        packet = fixture()
        packet["creations"][CORRECTED_ID] = packet["creations"].pop(CREATED_ID)
        with self.assertRaisesRegex(AuditError, "разным исходным"):
            plan(packet)
        packet = fixture()
        packet["deletion"]["checkpoint"]["source_meal_id"] = CORRECTED_ID
        with self.assertRaisesRegex(AuditError, "разным исходным"):
            plan(packet)
        packet = fixture()
        shared_target = packet["correction"]["checkpoint"]["destination_record_id"]
        packet["deletion"]["checkpoint"]["destination_record_id"] = shared_target
        with self.assertRaisesRegex(AuditError, "разные записи назначения"):
            plan(packet)

    def test_rejects_missing_unsupported_and_stale_operation_evidence(self):
        for change in (
            lambda packet: packet["creations"].clear(),
            lambda packet: packet["creations"][CREATED_ID].pop("stock_state"),
            lambda packet: packet["creations"][CREATED_ID]["stock_state"].update(status="pending"),
            lambda packet: packet["correction"].pop("checkpoint"),
            lambda packet: packet["correction"]["stock_after"].update(status="completed"),
            lambda packet: packet["correction"]["destination"].update(revision="a" * 64),
            lambda packet: packet["deletion"].pop("delete_revision"),
            lambda packet: packet["deletion"]["stock_before"].update(status="pending"),
            lambda packet: packet["before"]["meals"].pop(1),
        ):
            packet = fixture()
            change(packet)
            with self.assertRaises(AuditError):
                plan(packet)

    def test_rejects_drift_in_any_part_of_the_full_final_snapshot(self):
        for change in (
            lambda packet: packet["after"].update(cursor="44"),
            lambda packet: packet["after"]["meals"][-1]["details"].update(known=1),
            lambda packet: packet["after"]["meals"][0].update(grams=181),
            lambda packet: packet["after"]["meals"][1].update(revision=4),
            lambda packet: packet["after"]["meals"].append(deepcopy(packet["before"]["meals"][1])),
        ):
            packet = fixture()
            change(packet)
            with self.assertRaises(AuditError):
                plan(packet)

    def test_cli_emits_only_aggregates_and_leaves_input_unchanged(self):
        packet = fixture()
        report, commands = plan(packet)
        with TemporaryDirectory() as directory:
            path = Path(directory) / "mixed.json"
            cli = [sys.executable, str(Path(__file__).with_name("plan_meal_return_mixed.py")), str(path)]
            for valid in (True, False):
                if not valid:
                    packet["after"]["meals"][0]["name"] = "Вымышленный дрейф"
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
                for private in (DAY, CREATED_ID, CORRECTED_ID, DELETED_ID, "Вымышленн",
                                *(command["idempotency_key"] for command in commands)):
                    self.assertNotIn(private, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
