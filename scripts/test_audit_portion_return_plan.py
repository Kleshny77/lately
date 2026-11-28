"""Verify that a portion return plan is tied to a checked destination revision."""

from copy import deepcopy
from decimal import localcontext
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
from plan_portion_return import REASON, plan


DAY = "2026-11-07"
SOURCE_ID = "12345678-1234-4abc-8def-123456789abc"
DESTINATION_ID = "native:synthetic-destination"
PRIVATE = "synthetic-private-record"
RAW_FIELDS = [DAY, "13:09", "", PRIVATE, "135 г", "", "3.425", "", "", "", "Старая заметка"]


def raw_revision(raw):
    return sha256(json.dumps([raw, True], ensure_ascii=False, separators=(",", ":")).encode()).hexdigest()


DESTINATION_REVISION = raw_revision(RAW_FIELDS)


def packet():
    previous = {
        "id": SOURCE_ID, "name": PRIVATE, "date": DAY, "recorded_at": DAY + "T00:12:23.345678Z",
        "grams": 135, "revision": 1, "protein_mg_per_100g": 2537, "protein_mg": 3425,
    }
    unchanged = {"id": "existing", "anything": {"type": True, "amounts": [1, 2]}}
    return {
        "before": {"cursor": "41", "meals": [unchanged, previous]},
        "after": {"cursor": "42", "meals": [{**previous, "grams": 110, "revision": 2, "protein_mg": 2791},
                                          deepcopy(unchanged)]},
        "checkpoint": {
            "source_meal_id": SOURCE_ID, "destination_record_id": DESTINATION_ID,
            "destination_revision": DESTINATION_REVISION,
        },
        "correction_request": {"grams": 110, "revision": 1},
        "stock_before": {"status": "not_requested"},
        "stock_after": {"status": "not_requested"},
        "destination": {
            "id": DESTINATION_ID, "kind": "meal", "source": "native", "active": True,
            "revision": DESTINATION_REVISION, "consumption_id": None,
            "raw": RAW_FIELDS.copy(),
        },
    }


def plan_document(source):
    return plan(read_export(StringIO(json.dumps(source))))


def capture_destination(source):
    revision = raw_revision(source["destination"]["raw"])
    source["destination"]["revision"] = source["checkpoint"]["destination_revision"] = revision


class PortionReturnPlanTests(unittest.TestCase):
    def test_builds_single_edit_and_preserves_existing_destination_fields(self):
        source = packet()
        report, replay = plan_document(source)
        self.assertEqual(report, {
            "schema_version": 1, "cursor_advance": 1, "unchanged_meals": 1, "corrected_meals": 1,
            "before_grams": 135, "after_grams": 110, "before_protein_mg": 3425, "after_protein_mg": 2791,
        })
        self.assertEqual(replay["body"], {
            "record_id": DESTINATION_ID, "revision": DESTINATION_REVISION, "reason": REASON,
            "fields": {"portion": "110 г", "protein_g": 2.791},
        })
        uid = UUID(replay["idempotency_key"])
        self.assertEqual((str(uid), uid.version), (replay["idempotency_key"], 5))
        source["before"]["meals"].reverse()
        self.assertEqual(plan_document(source), (report, replay))
        self.assertEqual((source["destination"]["raw"][1], source["destination"]["raw"][10]),
                         ("13:09", "Старая заметка"))
        source["before"]["meals"][0]["revision"] = source["correction_request"]["revision"] = 2
        source["after"]["meals"][0]["revision"] = 3
        self.assertNotEqual(plan_document(source)[1]["idempotency_key"], replay["idempotency_key"])

    def test_unknown_and_zero_protein_remain_distinct(self):
        for protein, raw_protein in ((None, ""), (0, "0.0")):
            source = packet()
            for meal in (source["before"]["meals"][1], source["after"]["meals"][0]):
                meal.update(protein_mg_per_100g=protein, protein_mg=protein)
            source["destination"]["raw"][6] = raw_protein
            capture_destination(source)
            with self.subTest(protein=protein):
                report, replay = plan_document(source)
                self.assertEqual((report["before_protein_mg"], report["after_protein_mg"]), (protein, protein))
                self.assertEqual(replay["body"]["fields"]["protein_g"], protein)
                source["destination"]["raw"][6] = "0" if protein is None else ""
                capture_destination(source)
                with self.assertRaisesRegex(AuditError, "Белок записи назначения расходится"):
                    plan_document(source)

    def test_rejects_stale_or_wrong_destination_and_absent_proof_of_link_state(self):
        for fields in (
            {"id": "another-record"}, {"revision": "b" * 64}, {"kind": "journal"}, {"source": "sheets"},
            {"active": False}, {"active": 1}, {"consumption_id": "linked"},
        ):
            source = packet()
            source["destination"].update(fields)
            with self.subTest(destination=fields), self.assertRaises(AuditError):
                plan_document(source)
        for field in ("revision", "consumption_id"):
            source = packet()
            del source["destination"][field]
            with self.subTest(missing=field), self.assertRaises(AuditError):
                plan_document(source)
        for revision in ("A" * 64, "a" * 63, True):
            source = packet()
            source["checkpoint"]["destination_revision"] = revision
            with self.subTest(revision=revision), self.assertRaises(AuditError):
                plan_document(source)

    def test_refuses_conflicting_destination_raw_fields(self):
        for index, value in (
            (0, "2026-11-08"), (3, "Другое название"), (4, "130–140 г"), (4, "134 г"), (5, "0"),
            (6, "3.424999999"), (6, "NaN"), (7, "0.1"), (8, "1.2"), (10, None),
        ):
            source = packet()
            source["destination"]["raw"][index] = value
            capture_destination(source)
            with self.subTest(index=index, value=value), self.assertRaises(AuditError):
                plan_document(source)
        source = packet()
        source["destination"]["raw"][6] = "3,4250"
        capture_destination(source)
        with localcontext() as context:
            context.prec = 2
            self.assertEqual(plan_document(source)[0]["before_protein_mg"], 3425)

    def test_checks_native_raw_width_utf8_and_captured_revision(self):
        source = packet()
        source["destination"]["raw"][10] = "Другая заметка"
        with self.assertRaisesRegex(AuditError, "Содержимое записи назначения расходится"):
            plan_document(source)
        for raw in (RAW_FIELDS[:-1], RAW_FIELDS + [""], [*RAW_FIELDS[:-1], None]):
            source = packet()
            source["destination"]["raw"] = raw
            capture_destination(source)
            with self.subTest(raw=raw), self.assertRaisesRegex(AuditError, "11 текстовых полей"):
                plan_document(source)
        source = packet()
        source["destination"]["raw"][10] = "\ud800"
        with self.assertRaisesRegex(AuditError, "UTF-8"):
            plan_document(source)
        source["destination"]["raw"][10] = "Заметка\x00на месте"
        capture_destination(source)
        self.assertNotIn("note", plan_document(source)[1]["body"]["fields"])

    def test_rejects_incomplete_or_unexpected_stock_state(self):
        for position in ("stock_before", "stock_after"):
            for state in (None, {"status": "pending"}, {"status": "completed"},
                          {"status": "not_requested", "debit": None}):
                source = packet()
                source[position] = state
                with self.subTest(position=position, state=state), self.assertRaisesRegex(AuditError, "списания"):
                    plan_document(source)

    def test_rejects_extra_fields_wrong_revision_noop_and_wrong_recalculation(self):
        for fields in ({"revision": False}, {"revision": 2}, {"grams": 135}, {"grams": 109}, {"grams": 110.0},
                       {"grams": 100001}, {"voice_transcript": None}):
            source = packet()
            source["correction_request"].update(fields)
            with self.subTest(command=fields), self.assertRaises(AuditError):
                plan_document(source)
        for fields in (
            {"revision": 3}, {"protein_mg": 2790}, {"protein_mg_per_100g": 2538}, {"name": "Другое название"},
            {"protein_estimate": None}, {"prepared_portion": None}, {"household_portion": None},
            {"recorded_at": "2026-11-07T00:12:24Z"}, {"date": "2026-11-08"}, {"grams": 110.0},
        ):
            source = packet()
            source["after"]["meals"][0].update(fields)
            with self.subTest(after=fields), self.assertRaises(AuditError):
                plan_document(source)
        source = packet()
        source["before"]["meals"][1]["composition_version_id"] = None
        with self.assertRaises(AuditError):
            plan_document(source)

    def test_exact_snapshot_delta_includes_identity_and_unrelated_values(self):
        for cursor in (42, "042", "41", "43"):
            source = packet()
            source["after"]["cursor"] = cursor
            with self.subTest(cursor=cursor), self.assertRaises(AuditError):
                plan_document(source)
        source = packet()
        source["after"]["meals"][1]["anything"]["type"] = 1
        with self.assertRaisesRegex(AuditError, "другая запись"):
            plan_document(source)
        source = packet()
        source["after"]["meals"][1]["id"] = "new"
        with self.assertRaises(AuditError):
            plan_document(source)
        source = packet()
        source["after"]["meals"].append(deepcopy(source["after"]["meals"][1]))
        with self.assertRaises(AuditError):
            plan_document(source)

    def test_cli_keeps_input_and_prints_only_aggregate_values(self):
        source = packet()
        script = Path(__file__).with_name("plan_portion_return.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.json"
            encoded = json.dumps(source)
            path.write_text(encoded, encoding="utf-8")
            command = [sys.executable, script, path]
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), plan_document(source)[0])
            self.assertEqual(path.read_text(encoding="utf-8"), encoded)
            self.assertEqual(list(Path(directory).iterdir()), [path])
            for detail in (SOURCE_ID, DESTINATION_ID, DESTINATION_REVISION, PRIVATE, "idempotency_key", DAY):
                self.assertNotIn(detail, result.stdout + result.stderr)
            source["destination"]["revision"] = PRIVATE
            path.write_text(json.dumps(source), encoding="utf-8")
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((result.returncode, result.stdout), (1, ""))
            self.assertTrue(result.stderr)
            self.assertNotIn(PRIVATE, result.stderr)
