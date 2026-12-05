"""Verify that a return plan proves a single simple new meal from saved API data."""

from copy import deepcopy
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock
from uuid import UUID

from audit_prime_meals import AuditError, read_export
from plan_meal_return import MAX_CURSOR, UnsupportedMealTimeError, plan
from rehearse_meal_return import RehearsalError, apply_return


DAY = "2026-11-07"
NEW_ID = "12345678-1234-4abc-8def-123456789abc"
PRIVATE = "synthetic-private-name"
LOCAL_INSTANT = DAY + "T01:05:00.654321+03:00"
UTC_INSTANT = "2026-11-06T22:05:00.654321Z"
DESTINATION_ID = "43215678-1234-4abc-8def-123456789abc"


def packet():
    old = {"id": "existing", "name": "Старый приём", "history": {"fraction": [1, 3], "known": True}}
    new = {
        "id": NEW_ID, "name": PRIVATE, "date": DAY, "grams": 135,
        "recorded_at": DAY + "T00:12:23.345678Z", "revision": 1,
        "protein_mg_per_100g": 2537, "protein_mg": 3425,
    }
    return {
        "before": {"cursor": "41", "meals": [old]},
        "after": {"cursor": "42", "meals": [new, deepcopy(old)]},
        "created_meal_id": NEW_ID,
        "create_request": {"name": f" \u0085{PRIVATE}\t", "date": DAY, "grams": 135, "protein_mg_per_100g": 2537},
        "stock_state": {"status": "not_requested"},
    }


def plan_document(source):
    return plan(read_export(StringIO(json.dumps(source))))


def timed_packet():
    source = packet()
    source["create_request"]["consumed_at"] = LOCAL_INSTANT
    source["after"]["meals"][0]["consumed_at"] = UTC_INSTANT
    return source


class MealReturnPlanTests(unittest.TestCase):
    def test_one_simple_create_preserves_fields_and_picks_stable_uuid(self):
        source = packet()
        report, replay = plan_document(source)
        self.assertEqual(report, {
            "schema_version": 1, "cursor_advance": 1, "unchanged_meals": 1, "new_meals": 1,
            "grams": 135, "protein_mg": 3425,
        })
        self.assertEqual(replay["body"], {"date": DAY, "fields": {
            "food": PRIVATE, "portion": "135 г", "protein_g": 3.425,
        }})
        key = UUID(replay["idempotency_key"])
        self.assertEqual(key.version, 5)
        self.assertEqual(str(key), replay["idempotency_key"])
        source["after"]["meals"].reverse()
        self.assertEqual(plan_document(source), (report, replay))
        different = "12345678-1234-4abc-8def-123456789abd"
        source["created_meal_id"] = different
        source["after"]["meals"][1]["id"] = different
        self.assertNotEqual(plan_document(source)[1]["idempotency_key"], replay["idempotency_key"])

    def test_unknown_and_zero_stay_distinct(self):
        for mode in ("omitted", "null", "zero"):
            source = packet()
            command = source["create_request"]
            new = source["after"]["meals"][0]
            value = 0 if mode == "zero" else None
            if mode == "omitted":
                del command["protein_mg_per_100g"]
            else:
                command["protein_mg_per_100g"] = value
            new.update(protein_mg=value, protein_mg_per_100g=value)
            with self.subTest(mode=mode):
                report, replay = plan_document(source)
                self.assertEqual(report["protein_mg"], value)
                fields = replay["body"]["fields"]
                if mode == "zero":
                    self.assertEqual(fields["protein_g"], 0)
                else:
                    self.assertNotIn("protein_g", fields)

    def test_cursors_are_canonical_int64_and_advance_once(self):
        for before, after in ((41, "42"), ("041", "42"), ("41", "042"), ("+41", "42"), ("41", "٤٢"),
                              ("-1", "0"), ("41", "41"), ("41", "43"), ("41", str(MAX_CURSOR + 1))):
            source = packet()
            source["before"]["cursor"], source["after"]["cursor"] = before, after
            with self.subTest(before=before, after=after), self.assertRaises(AuditError):
                plan_document(source)
        source = packet()
        source["before"]["cursor"], source["after"]["cursor"] = str(MAX_CURSOR - 1), str(MAX_CURSOR)
        self.assertEqual(plan_document(source)[0]["cursor_advance"], 1)

    def test_refuses_edits_deletions_duplicate_ids_or_multiple_creates(self):
        variants = []
        source = packet()
        source["after"]["meals"][1]["name"] = "Изменённый старый приём"
        variants.append(source)
        source = packet()
        source["after"]["meals"].pop()
        variants.append(source)
        source = packet()
        source["after"]["meals"].append({"id": "another-new"})
        variants.append(source)
        source = packet()
        source["after"]["meals"].append(dict(source["after"]["meals"][1]))
        variants.append(source)
        source = packet()
        source["before"]["meals"].append(dict(source["before"]["meals"][0]))
        variants.append(source)
        source = packet()
        source["created_meal_id"] = NEW_ID.upper()
        variants.append(source)
        for index, source in enumerate(variants):
            with self.subTest(index=index), self.assertRaises(AuditError):
                plan_document(source)

    def test_old_rows_keep_their_structure_and_types_without_new_field_requirements(self):
        source = packet()
        old = source["after"]["meals"][1]
        old["history"] = {"known": True, "fraction": [1, 3]}
        self.assertEqual(plan_document(source)[0]["unchanged_meals"], 1)
        for value in (1, "true", None):
            old["history"]["known"] = value
            with self.subTest(value=value), self.assertRaisesRegex(AuditError, "ранее сохранённая запись"):
                plan_document(source)
        old["history"]["known"] = True
        old["history"]["fraction"][0] = 1.0
        with self.assertRaisesRegex(AuditError, "ранее сохранённая запись"):
            plan_document(source)

    def test_refuses_extra_fields_or_possible_stock_effects(self):
        for field in ("product_id", "composition_version_id", "protein_estimate", "voice_transcript",
                      "stock_debit", "stock_debit_pending_reason"):
            source = packet()
            source["create_request"][field] = None
            with self.subTest(create=field), self.assertRaises(AuditError):
                plan_document(source)
        for field in ("prepared_portion", "household_portion", "estimated_protein_mg", "anything_else"):
            source = packet()
            source["after"]["meals"][0][field] = None
            with self.subTest(snapshot=field), self.assertRaises(AuditError):
                plan_document(source)
        for state in ({}, {"status": "pending", "reason": "lot_unknown"}, {"status": "completed"},
                      {"status": "not_requested", "debit": None}):
            source = packet()
            source["stock_state"] = state
            with self.subTest(state=state), self.assertRaisesRegex(AuditError, "складского списания"):
                plan_document(source)

    def test_refuses_wrong_types_mismatched_protein_and_invalid_recipient_values(self):
        for fields in (
            {"grams": True}, {"grams": 0}, {"grams": 100001}, {"grams": 136},
            {"protein_mg_per_100g": False}, {"protein_mg_per_100g": -1},
            {"date": "2201-01-01"}, {"date": "1899-12-31"}, {"date": "2026-02-30"},
            {"name": "\u001cЕда"}, {"name": "🙂" * 161}, {"name": "Еда\x00"},
        ):
            source = packet()
            source["create_request"].update(fields)
            with self.subTest(command=fields), self.assertRaises(AuditError):
                plan_document(source)
        for fields in ({"revision": True}, {"revision": 2}, {"protein_mg": 3424}, {"grams": 135.0},
                       {"name": "Другое имя"}, {"recorded_at": "2026-11-07T25:00:00Z"}):
            source = packet()
            source["after"]["meals"][0].update(fields)
            with self.subTest(snapshot=fields), self.assertRaises(AuditError):
                plan_document(source)

    def test_cli_preserves_input_and_outputs_only_aggregates(self):
        script = Path(__file__).with_name("plan_meal_return.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.json"
            source = packet()
            raw = json.dumps(source)
            path.write_text(raw, encoding="utf-8")
            command = [sys.executable, script, path]
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), plan_document(source)[0])
            for private in (PRIVATE, NEW_ID, DAY, "recorded_at", "idempotency_key"):
                self.assertNotIn(private, result.stdout + result.stderr)
            self.assertEqual(path.read_text(encoding="utf-8"), raw)
            self.assertEqual(list(Path(directory).iterdir()), [path])

            source["created_meal_id"] = PRIVATE
            path.write_text(json.dumps(source), encoding="utf-8")
            result = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((result.returncode, result.stdout), (1, ""))
            self.assertTrue(result.stderr)
            self.assertNotIn(PRIVATE, result.stderr)


class TimedMealReturnTests(unittest.TestCase):
    def test_exact_timestamp_and_calendar_date_are_independent(self):
        source = timed_packet()
        original = deepcopy(source)
        report, command = plan(source, recipient="lately")
        self.assertEqual(source, original)
        self.assertEqual(command["body"], {
            "name": PRIVATE, "date": DAY, "grams": 135,
            "protein_mg_per_100g": 2537, "consumed_at": UTC_INSTANT,
        })
        source["create_request"]["consumed_at"] = UTC_INSTANT
        self.assertEqual(plan(source, recipient="lately"), (report, command))

    def test_cli_requires_explicit_recipient_and_prints_no_private_fields(self):
        script = Path(__file__).with_name("plan_meal_return.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / "timed.json"
            source = timed_packet()
            path.write_text(json.dumps(source), encoding="utf-8")
            command = [sys.executable, script, path]
            refused = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((refused.returncode, refused.stdout), (1, ""))
            self.assertIn("Архивный получатель", refused.stderr)
            checked = subprocess.run([*command, "--recipient", "lately"], capture_output=True, text=True, timeout=5)
            self.assertEqual(checked.returncode, 0, checked.stderr)
            self.assertEqual(json.loads(checked.stdout), plan(source, recipient="lately")[0])
            for value in (PRIVATE, UTC_INSTANT, LOCAL_INSTANT, NEW_ID):
                self.assertNotIn(value, refused.stderr + checked.stdout + checked.stderr)

    def test_archive_has_no_write_path_for_exact_time(self):
        for field in (None, "create_request", "snapshot"):
            source = timed_packet()
            if field == "create_request":
                del source["create_request"]["consumed_at"]
            elif field == "snapshot":
                del source["after"]["meals"][0]["consumed_at"]
            post = Mock()
            with self.subTest(field=field), self.assertRaises(UnsupportedMealTimeError):
                apply_return(source, post)
            post.assert_not_called()

    def test_incomplete_or_conflicting_source_stops_before_transport(self):
        for changes in (
            {"consumed_at": "2026-11-06T22:05:00.654322Z"},
            {"consumed_at": "2026-11-06T22:05:00.6543219Z"},
            {"consumed_at": "2026-11-06T22:05:00.654321"},
            {"consumed_at": None},
            {"date": "2026-11-06"},
            {"stock_debit": None},
        ):
            source = timed_packet()
            source["create_request"].update(changes)
            post = Mock()
            with self.subTest(changes=changes), self.assertRaises(AuditError):
                apply_return(source, post, recipient="lately")
            post.assert_not_called()
        post = Mock()
        with self.assertRaises(AuditError):
            apply_return(timed_packet(), post, recipient="unknown")
        post.assert_not_called()

    def test_retry_uses_the_same_command_and_accepts_destination_id(self):
        source = timed_packet()
        _, command = plan(source, recipient="lately")
        meal = {**source["after"]["meals"][0], "id": DESTINATION_ID, "recorded_at": DAY + "T18:00:00Z"}
        post = Mock(side_effect=[TimeoutError("lost response"), (201, meal)])
        with self.assertRaises(RehearsalError):
            apply_return(source, post, recipient="lately")
        self.assertEqual(apply_return(source, post, recipient="lately"), meal)
        self.assertEqual(post.call_count, 2)
        self.assertEqual(post.call_args_list[0], post.call_args_list[1])
        post.assert_called_with("/v1/meals", command["body"], command["idempotency_key"])

    def test_response_must_confirm_exact_creation(self):
        source = timed_packet()
        for changes in (
            {"consumed_at": "2026-11-06T22:05:00Z"}, {"consumed_at": None},
            {"date": "2026-11-06"}, {"id": "invalid"}, {"revision": 2},
            {"protein_mg": 0}, {"product_id": NEW_ID},
        ):
            meal = {**source["after"]["meals"][0], **changes}
            with self.subTest(changes=changes), self.assertRaises(RehearsalError):
                apply_return(source, Mock(return_value=(201, meal)), recipient="lately")
