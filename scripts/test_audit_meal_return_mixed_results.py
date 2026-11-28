"""Audit captured mixed meal return receipts, records and histories."""

from copy import deepcopy
from datetime import datetime
from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_meal_return_mixed import audit
from audit_prime_meals import AuditError, read_export
from plan_meal_return_mixed import plan
from test_audit_meal_return_mixed import CREATED_NAME, fixture


COUNTS = {
    "schema_version": 1, "verified_receipts": 3, "verified_records": 3,
    "created_meals": 1, "corrected_meals": 1, "hidden_meals": 1, "added_revisions": 2,
}
PREFIXES = {"create_meal": "native", "correct_portion": "record_edit", "hide_meal": "record_visibility"}
PRIVATE = "Вымышленная закрытая заметка"


def rehash(record):
    raw = json.dumps([record["raw"], record["active"]], ensure_ascii=False, separators=(",", ":")).encode()
    record["revision"] = sha256(raw).hexdigest()


def state(record):
    return {"raw": list(record["raw"]), "active": record["active"]}


def capture(*, tied_time=False, same_day=False):
    packet = fixture(("hide_meal", "create_meal", "correct_portion"))
    _, commands = plan(packet)
    received = {"packet": packet, "receipts": [], "records_after": {}, "histories_before": {}, "histories_after": {}}
    for command in commands:
        operation, body = command["operation"], command["body"]
        receipt_id = f'{PREFIXES[operation]}:{command["idempotency_key"]}'
        received["receipts"].append({"id": receipt_id, "created": True})
        if operation == "create_meal":
            after = {
                "id": receipt_id, "kind": "meal", "source": "native", "active": True, "consumption_id": None,
                "raw": [body["date"], "", "", body["fields"]["food"], "180 г", "", "0.0", "", "", "", ""],
                "created_at": 1722222222.5,
            }
            if same_day:
                after["created_at"] = datetime.fromisoformat("2026-11-06T21:03:00+00:00").timestamp()
                after["raw"][1] = "00:03"
                after["raw"][10] = "Время приблизительное: момент записи."
            rehash(after)
            received["records_after"][receipt_id] = after
            continue

        step = "correction" if operation == "correct_portion" else "deletion"
        before = packet[step]["destination"]
        before["created_at"] = 1722221100.25
        after = deepcopy(before)
        if step == "correction":
            after["raw"][4] = body["fields"]["portion"]
            after["raw"][6] = "2,791"
        else:
            after["active"] = False
        after["current_context"] = {"active": after["active"]}
        rehash(after)
        target = body["record_id"]
        received["records_after"][target] = after
        previous = {
            "id": "z-old-" + step, "before": {"raw": ["Дополнительный старый формат"], "active": True},
            "after": state(before), "reason": PRIVATE, "created_at": 1722222000.0,
        }
        new = {
            "id": receipt_id, "before": state(before), "after": state(after), "reason": body["reason"],
            "created_at": 1722222000.0 if tied_time else 1722222224.25,
        }
        received["histories_before"][target] = {"items": [previous]}
        received["histories_after"][target] = {"items": sorted(
            [deepcopy(previous), new], key=lambda item: (item["created_at"], item["id"]),
        )}
    return received


def targets(evidence):
    packet = evidence["packet"]
    return tuple(packet[step]["destination"]["id"] for step in ("correction", "deletion"))


class MixedMealReturnAuditTests(unittest.TestCase):
    def test_accepts_captured_history_with_exact_decimal_and_replayed_receipts(self):
        for tied_time in (False, True):
            with self.subTest(tied_time=tied_time):
                evidence = capture(tied_time=tied_time)
                original = deepcopy(evidence)
                self.assertEqual(audit(evidence), COUNTS)
                self.assertEqual(evidence, original)
                for receipt in evidence["receipts"]:
                    receipt["created"] = False
                self.assertEqual(audit(read_export(StringIO(json.dumps(evidence)))), COUNTS)

    def test_rejects_wrong_receipt_ids_flags_or_incomplete_destination_records(self):
        for change in (
            lambda evidence: evidence["receipts"].reverse(),
            lambda evidence: evidence["receipts"][0].update(id=PRIVATE),
            lambda evidence: evidence["receipts"][0].update(created=1),
            lambda evidence: evidence["receipts"].pop(),
            lambda evidence: evidence["records_after"].pop(targets(evidence)[0]),
            lambda evidence: evidence["records_after"].update({PRIVATE: {}}),
            lambda evidence: evidence["histories_before"].pop(targets(evidence)[1]),
            lambda evidence: evidence.update(extra=PRIVATE),
        ):
            evidence = capture()
            change(evidence)
            with self.assertRaises(AuditError):
                audit(evidence)

    def test_creation_matches_confirmed_input_and_its_actual_revision(self):
        for index, value in (
            (0, "2010-10-10"), (1, "09:09"), (2, PRIVATE), (3, PRIVATE), (4, "181 г"), (6, ""),
            (9, PRIVATE), (10, PRIVATE),
        ):
            evidence = capture()
            created = evidence["records_after"][evidence["receipts"][1]["id"]]
            created["raw"][index] = value
            rehash(created)
            with self.subTest(index=index), self.assertRaises(AuditError):
                audit(evidence)
        evidence = capture()
        created = evidence["records_after"][evidence["receipts"][1]["id"]]
        created["revision"] = "0" * 64
        with self.assertRaises(AuditError):
            audit(evidence)

    def test_same_day_creation_requires_moscow_time_and_the_automatic_note(self):
        self.assertEqual(audit(capture(same_day=True)), COUNTS)
        for index, value in ((1, ""), (1, "21:03"), (10, ""), (10, PRIVATE)):
            evidence = capture(same_day=True)
            created = evidence["records_after"][evidence["receipts"][1]["id"]]
            created["raw"][index] = value
            rehash(created)
            with self.subTest(index=index, value=value), self.assertRaisesRegex(AuditError, "Дополнительные поля"):
                audit(evidence)

    def test_edited_and_hidden_records_keep_protected_values_and_correct_revisions(self):
        for field, value in (("id", PRIVATE), ("source", PRIVATE), ("consumption_id", PRIVATE),
                             ("kind", "journal"), ("created_at", 1722221101), ("created_at", True)):
            evidence = capture()
            edited = evidence["records_after"][targets(evidence)[0]]
            edited[field] = value
            with self.subTest(field=field, value=value), self.assertRaisesRegex(AuditError, "защищённые"):
                audit(evidence)
        for target_index, raw_index, value in (
            (0, 1, "09:09"), (0, 6, "2.792"), (0, 10, PRIVATE), (1, 4, "45 г"), (1, 10, PRIVATE),
        ):
            evidence = capture()
            record = evidence["records_after"][targets(evidence)[target_index]]
            record["raw"][raw_index] = value
            rehash(record)
            with self.subTest(target=target_index, raw=raw_index), self.assertRaises(AuditError):
                audit(evidence)
        evidence = capture()
        evidence["records_after"][targets(evidence)[1]]["revision"] = "0" * 64
        with self.assertRaisesRegex(AuditError, "содержимым"):
            audit(evidence)

    def test_requires_complete_exact_history_and_consistent_new_revision(self):
        for change in (
            lambda entries: entries.pop(0),
            lambda entries: entries.append(entries[-1]),
            lambda entries: entries.reverse(),
            lambda entries: entries[0].update(reason="Изменилась заметка предыдущей ревизии"),
            lambda entries: entries[0].update(created_at=1722222000),
            lambda entries: entries[1].update(id=PRIVATE),
            lambda entries: entries[1].update(reason=PRIVATE),
            lambda entries: entries[1]["before"].update(active=False),
            lambda entries: entries[1]["after"]["raw"].__setitem__(4, "3 г"),
            lambda entries: entries[1].update(created_at=float("nan")),
        ):
            evidence = capture()
            change(evidence["histories_after"][targets(evidence)[0]]["items"])
            with self.assertRaises(AuditError):
                audit(evidence)
        evidence = capture()
        edited, hidden = targets(evidence)
        previous_id = evidence["histories_before"][edited]["items"][0]["id"]
        for key in ("histories_before", "histories_after"):
            evidence[key][hidden]["items"][0]["id"] = previous_id
        with self.assertRaisesRegex(AuditError, "в истории разных записей"):
            audit(evidence)
        evidence = capture()
        edited = targets(evidence)[0]
        for key in ("histories_before", "histories_after"):
            evidence[key][edited]["items"][0]["before"]["active"] = 1
        with self.assertRaises(AuditError):
            audit(evidence)

    def test_cli_emits_counters_and_keeps_capture_private_and_unchanged(self):
        evidence = capture()
        with TemporaryDirectory() as directory:
            path = Path(directory) / "capture.json"
            cli = [sys.executable, str(Path(__file__).with_name("audit_meal_return_mixed.py")), str(path)]
            for valid in (True, False):
                if not valid:
                    evidence["histories_after"][targets(evidence)[0]]["items"][0]["reason"] = "Подмена"
                payload = json.dumps(evidence).encode()
                path.write_bytes(payload)
                result = subprocess.run(cli, capture_output=True, text=True, timeout=10)
                self.assertEqual(path.read_bytes(), payload)
                if valid:
                    self.assertEqual((result.returncode, result.stderr), (0, ""))
                    self.assertEqual(json.loads(result.stdout), COUNTS)
                else:
                    self.assertEqual((result.returncode, result.stdout), (1, ""))
                    self.assertTrue(result.stderr)
                for private in (PRIVATE, CREATED_NAME, str(path), *targets(evidence),
                                *(receipt["id"] for receipt in evidence["receipts"])):
                    self.assertNotIn(private, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
