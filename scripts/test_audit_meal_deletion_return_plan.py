"""Verify the local plan for returning one confirmed meal deletion."""

from copy import deepcopy
from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from uuid import UUID

from audit_prime_meals import AuditError, read_export
from plan_meal_deletion_return import REASON, plan
from plan_meal_return import MAX_CURSOR


DAY = "2026-11-07"
SOURCE_ID = "12345678-1234-4abc-8def-123456789abc"
DESTINATION_ID = "native:synthetic-destination"
PRIVATE = "synthetic-private-record"


def capture_destination(source):
    destination = source["destination"]
    encoded = json.dumps([destination["raw"], True], ensure_ascii=False, separators=(",", ":")).encode()
    revision = sha256(encoded).hexdigest()
    destination["revision"] = source["checkpoint"]["destination_revision"] = revision


def packet():
    deleted = {
        "id": SOURCE_ID, "name": PRIVATE, "date": DAY, "recorded_at": DAY + "T00:12:23.345678Z",
        "grams": 135, "revision": 3, "protein_mg_per_100g": 2537, "protein_mg": 3425,
    }
    unchanged = {"id": "existing", "fields": {"known": True, "values": [1, 2]}}
    source = {
        "before": {"cursor": "41", "meals": [unchanged, deleted]},
        "after": {"cursor": "42", "meals": [deepcopy(unchanged)]},
        "changes": {"cursor": "42", "has_more": False, "changes": [{"cursor": "42", "meal_id": SOURCE_ID, "kind": "delete"}]},
        "checkpoint": {"source_meal_id": SOURCE_ID, "destination_record_id": DESTINATION_ID},
        "delete_revision": 3,
        "stock_before": {"status": "not_requested"},
        "destination": {
            "id": DESTINATION_ID, "kind": "meal", "source": "native", "active": True, "consumption_id": None,
            "raw": [DAY, "13:09", "", PRIVATE, "135 г", "", "3.425", "", "", "", "Старая заметка"],
        },
    }
    capture_destination(source)
    return source


def plan_document(source):
    return plan(read_export(StringIO(json.dumps(source))))


class MealDeletionReturnPlanTests(unittest.TestCase):
    def test_builds_one_stable_visibility_command_from_confirmed_delete(self):
        source = packet()
        report, replay = plan_document(source)
        self.assertEqual(report, {
            "schema_version": 1, "cursor_advance": 1, "unchanged_meals": 1, "deleted_meals": 1,
            "grams": 135, "protein_mg": 3425,
        })
        self.assertEqual(replay["body"], {
            "record_id": DESTINATION_ID, "revision": source["destination"]["revision"],
            "active": False, "reason": REASON,
        })
        uid = UUID(replay["idempotency_key"])
        self.assertEqual((str(uid), uid.version), (replay["idempotency_key"], 5))
        source["before"]["meals"].reverse()
        self.assertEqual(plan_document(source), (report, replay))
        source["before"]["cursor"] = "42"
        source["after"]["cursor"] = source["changes"]["cursor"] = source["changes"]["changes"][0]["cursor"] = "43"
        self.assertNotEqual(plan_document(source)[1]["idempotency_key"], replay["idempotency_key"])

    def test_accepts_empty_final_snapshot_and_keeps_zero_separate_from_unknown(self):
        for protein_mg, raw in ((None, ""), (0, "0.0")):
            source = packet()
            remaining, deleted = source["before"]["meals"]
            source["before"]["meals"].remove(remaining)
            source["after"]["meals"].clear()
            deleted.update(protein_mg=protein_mg, protein_mg_per_100g=protein_mg)
            source["destination"]["raw"][6] = raw
            capture_destination(source)
            with self.subTest(protein_mg=protein_mg):
                report, replay = plan_document(source)
                self.assertEqual((report["unchanged_meals"], report["protein_mg"]), (0, protein_mg))
                self.assertIs(replay["body"]["active"], False)

    def test_requires_exact_delete_event_and_complete_page(self):
        for fields in ({"has_more": True}, {"has_more": 0}, {"has_more": None}, {"cursor": 42}, {"cursor": "041"},
                       {"changes": []}, {"changes": None}, {"changes": "missing"}):
            source = packet()
            source["changes"].update(fields)
            with self.subTest(page=fields), self.assertRaisesRegex(AuditError, "единственное подтверждённое"):
                plan_document(source)
        for fields in ({"kind": "upsert"}, {"cursor": "41"}, {"cursor": "042"}, {"meal_id": "other"}, {"meal": None}):
            source = packet()
            source["changes"]["changes"][0].update(fields)
            with self.subTest(event=fields), self.assertRaisesRegex(AuditError, "единственное подтверждённое"):
                plan_document(source)
        source = packet()
        page = source["changes"]["changes"]
        page.append(dict(page[0]))
        with self.assertRaisesRegex(AuditError, "единственное подтверждённое"):
            plan_document(source)
        del source["changes"]
        with self.assertRaisesRegex(AuditError, "единственное подтверждённое"):
            plan_document(source)

    def test_requires_one_cursor_step_and_only_target_removed(self):
        for cursor in (42, "042", "41", "43"):
            source = packet()
            source["after"]["cursor"] = cursor
            with self.subTest(cursor=cursor), self.assertRaises(AuditError):
                plan_document(source)
        for rows in ([], [{"id": "new"}], packet()["before"]["meals"]):
            source = packet()
            source["after"]["meals"] = rows
            with self.subTest(rows=rows), self.assertRaisesRegex(AuditError, "исчезнуть только"):
                plan_document(source)
        source = packet()
        source["after"]["meals"][0]["fields"]["known"] = 1
        with self.assertRaisesRegex(AuditError, "изменилась другая запись"):
            plan_document(source)
        source = packet()
        source["after"]["meals"].append(deepcopy(source["after"]["meals"][0]))
        with self.assertRaisesRegex(AuditError, "повторяется идентификатор"):
            plan_document(source)

    def test_rejects_unsupported_stock_state_and_unchecked_revision(self):
        for stock in (None, {"status": "pending"}, {"status": "completed"}, {"status": "not_requested", "debit": None}):
            source = packet()
            source["stock_before"] = stock
            with self.subTest(stock=stock), self.assertRaisesRegex(AuditError, "отсутствия списания"):
                plan_document(source)
        for value in (3.0, "3", 2, -1, True, None):
            source = packet()
            source["delete_revision"] = value
            with self.subTest(revision=value), self.assertRaisesRegex(AuditError, "Ревизия команды удаления"):
                plan_document(source)
        source = packet()
        source["before"]["meals"][1]["revision"] = source["delete_revision"] = MAX_CURSOR
        with self.assertRaisesRegex(AuditError, "Некорректная исходная ревизия"):
            plan_document(source)

    def test_refuses_non_simple_source_and_stale_or_corrupt_destination(self):
        for fields in (
            {"grams": 0}, {"protein_mg": 3424}, {"protein_mg_per_100g": True}, {"product_id": None},
            {"estimated_protein_mg": None}, {"prepared_portion": None}, {"household_portion": None},
            {"recorded_at": "2026-11-07T25:00:00Z"},
        ):
            source = packet()
            source["before"]["meals"][1].update(fields)
            with self.subTest(source=fields), self.assertRaises(AuditError):
                plan_document(source)
        for fields in ({"id": "other"}, {"source": "sheets"}, {"active": False}, {"consumption_id": "linked"},
                       {"revision": "b" * 64}):
            source = packet()
            source["destination"].update(fields)
            with self.subTest(destination=fields), self.assertRaises(AuditError):
                plan_document(source)
        source = packet()
        source["destination"]["raw"][10] = "Изменённая заметка"
        with self.assertRaisesRegex(AuditError, "расходится с её ревизией"):
            plan_document(source)

    def test_cli_keeps_input_and_never_prints_ids_revisions_names_or_private_paths(self):
        source = packet()
        script = Path(__file__).with_name("plan_meal_deletion_return.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.json"
            encoded = json.dumps(source)
            path.write_text(encoded, encoding="utf-8")
            command = [sys.executable, script, path]
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), plan_document(source)[0])
            for value in (PRIVATE, SOURCE_ID, DESTINATION_ID, source["destination"]["revision"], DAY, "idempotency_key"):
                self.assertNotIn(value, result.stdout + result.stderr)
            self.assertEqual(path.read_text(encoding="utf-8"), encoded)
            self.assertEqual(list(Path(directory).iterdir()), [path])
            source["changes"]["changes"][0]["meal_id"] = PRIVATE
            path.write_text(json.dumps(source), encoding="utf-8")
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((result.returncode, result.stdout), (1, ""))
            self.assertTrue(result.stderr)
            self.assertNotIn(PRIVATE, result.stderr)
