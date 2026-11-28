"""Verify a local batch replay plan built from paginated sync changes."""

from copy import deepcopy
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_prime_meals import AuditError
from meal_return_journal import MAX_PAGE_SIZE
from plan_meal_return import plan as plan_single
from plan_meal_return_batch import plan


NAME = "Вымышленный йогурт"
DAY = "2026-11-07"
FIRST_CURSOR = 40


def pages(events, page_size=2):
    result = []
    for start in range(0, len(events), page_size):
        changes = events[start:start + page_size]
        result.append({
            "cursor": changes[-1]["cursor"], "has_more": start + page_size < len(events), "changes": changes,
        })
    return result


def fixture(densities=(2537, 2537, None), page_size=2):
    old = {"id": "existing", "metadata": {"known": True, "values": [1, 2]}}
    new = []
    creations = {}
    events = []
    for index, density in enumerate(densities, 1):
        identifier = f"12345678-1234-4abc-8def-{index:012x}"
        command = {"name": NAME, "date": DAY, "grams": 135}
        if density is not None:
            command["protein_mg_per_100g"] = density
        meal = {
            **command, "id": identifier, "revision": 1, "recorded_at": DAY + "T09:00:01.12Z",
            "protein_mg_per_100g": density, "protein_mg": None if density is None else (135 * density + 50) // 100,
        }
        new.append(meal)
        creations[identifier] = {"create_request": command, "stock_state": {"status": "not_requested"}}
        events.append({
            "cursor": str(FIRST_CURSOR + index), "kind": "upsert", "meal_id": identifier, "meal": deepcopy(meal),
        })
    return {
        "before": {"cursor": str(FIRST_CURSOR), "meals": [old]},
        "after": {"cursor": str(FIRST_CURSOR + len(new)), "meals": [*reversed(new), deepcopy(old)]},
        "change_pages": pages(events, page_size),
        "creations": creations,
    }


class MealReturnBatchPlanTests(unittest.TestCase):
    def test_keeps_journal_order_same_value_creations_and_single_plan_keys(self):
        packet = fixture()
        original = deepcopy(packet)
        report, commands = plan(packet)
        self.assertEqual(report, {
            "schema_version": 1, "cursor_advance": 3, "unchanged_meals": 1, "new_meals": 3,
            "grams": 405, "known_protein_meals": 2, "known_protein_mg": 6850,
        })
        self.assertEqual(commands[0]["body"], commands[1]["body"])
        self.assertEqual(len({command["idempotency_key"] for command in commands}), 3)
        single_commands = []
        for page in packet["change_pages"]:
            for event in page["changes"]:
                identifier = event["meal_id"]
                _, command = plan_single({
                    "before": packet["before"], "after": {"cursor": "41", "meals": [*packet["before"]["meals"], event["meal"]]},
                    "created_meal_id": identifier, **packet["creations"][identifier],
                })
                single_commands.append(command)
        self.assertEqual(commands, single_commands)
        self.assertEqual(plan(deepcopy(packet)), (report, commands))
        self.assertEqual(packet, original)

    def test_counts_explicit_zero_and_separates_unknown(self):
        for densities, known, total in (((None, 0, None), 1, 0), ((None,), 0, None)):
            packet = fixture(densities)
            with self.subTest(densities=densities):
                report, commands = plan(packet)
                self.assertEqual((report["known_protein_meals"], report["known_protein_mg"]), (known, total))
                if known:
                    self.assertEqual(commands[1]["body"]["fields"]["protein_g"], 0)
                self.assertNotIn("protein_g", commands[0]["body"]["fields"])

    def test_requires_every_page_and_its_exact_tail_cursor_and_boolean(self):
        for page_index, field, replacement in (
            (0, "has_more", False), (0, "has_more", 1), (1, "has_more", True), (1, "has_more", 0),
            (0, "cursor", "41"), (0, "cursor", "042"), (1, "cursor", 43), (1, "changes", []),
        ):
            packet = fixture()
            packet["change_pages"][page_index][field] = replacement
            with self.subTest(field=field, value=replacement), self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        packet["change_pages"].pop()
        packet["change_pages"][0]["has_more"] = False
        with self.assertRaisesRegex(AuditError, "все новые"):
            plan(packet)
        with self.assertRaises(AuditError):
            plan({**fixture(), "change_pages": []})

    def test_enforces_server_page_size(self):
        densities = (None,) * (MAX_PAGE_SIZE + 1)
        self.assertEqual(len(plan(fixture(densities, MAX_PAGE_SIZE))[1]), MAX_PAGE_SIZE + 1)
        with self.assertRaisesRegex(AuditError, "до 200"):
            plan(fixture(densities, MAX_PAGE_SIZE + 1))

    def test_rejects_unknown_malformed_repeated_and_inconsistent_events(self):
        for fields in ({"kind": "delete"}, {"cursor": "044"}, {"cursor": 43}, {"meal_id": "existing"},
                       {"meal_id": []}, {"meal": None}, {"extra": "field"}):
            packet = fixture()
            packet["change_pages"][1]["changes"][0].update(fields)
            with self.subTest(fields=fields), self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        first = packet["change_pages"][0]["changes"][0]
        packet["change_pages"][1]["changes"][0] = {**first, "cursor": "43"}
        with self.assertRaisesRegex(AuditError, "один раз"):
            plan(packet)
        packet = fixture()
        packet["change_pages"][0]["changes"][0]["meal"]["revision"] = True
        with self.assertRaisesRegex(AuditError, "конечным снимком"):
            plan(packet)

    def test_requires_exact_snapshot_delta_and_creation_evidence(self):
        for mutation in (
            lambda packet: packet["after"]["meals"][-1]["metadata"].update(known=1),
            lambda packet: packet["after"]["meals"].pop(),
            lambda packet: packet["after"].update(cursor="44"),
            lambda packet: packet["creations"].update(unrelated={}),
            lambda packet: packet["creations"].pop(next(iter(packet["creations"]))),
        ):
            packet = fixture()
            mutation(packet)
            with self.assertRaises(AuditError):
                plan(packet)
        with self.assertRaises(AuditError):
            plan(fixture(()))
        for evidence in ({"stock_state": {"status": "pending"}}, {"create_request": {"name": NAME}}):
            packet = fixture()
            next(iter(packet["creations"].values())).update(evidence)
            with self.subTest(evidence=evidence), self.assertRaises(AuditError):
                plan(packet)
        packet = fixture()
        packet["after"]["meals"][0]["revision"] = packet["change_pages"][1]["changes"][0]["meal"]["revision"] = 2
        with self.assertRaisesRegex(AuditError, "первая ревизия"):
            plan(packet)

    def test_cli_emits_aggregate_only_and_never_changes_input(self):
        packet = fixture()
        report, commands = plan(packet)
        with TemporaryDirectory() as directory:
            path = Path(directory) / "batch.json"
            cli = [sys.executable, str(Path(__file__).with_name("plan_meal_return_batch.py")), str(path)]
            for valid in (True, False):
                if not valid:
                    packet["change_pages"][0]["changes"][0]["meal"]["name"] = DAY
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
                for value in (NAME, DAY, *packet["creations"], *(command["idempotency_key"] for command in commands)):
                    self.assertNotIn(value, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
