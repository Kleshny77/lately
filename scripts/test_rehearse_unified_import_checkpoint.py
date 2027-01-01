from base64 import b64decode
import json
from contextlib import contextmanager
from hashlib import sha256
from os import getpid
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from unittest import TestCase
from unittest.mock import Mock

from demo_linked_import import PNG_BASE64
from rehearse_attachment_import import Attachment
from rehearse_unified_import import RehearsalError
from rehearse_unified_import_checkpoint import resume_checkpoint, save_checkpoint
from test_rehearse_unified_import import FIRST_ID, HIDDEN_ID, SECOND_ID, stock_chain


RECEIVER_ID = "00000000-0000-4000-8000-000000000004"
OTHER_RECEIVER_ID = "00000000-0000-4000-8000-000000000005"
ORIGINAL = b64decode(PNG_BASE64)
WRITES = {"apply_chain", "apply_history", "store_original"}


class FileReceiver:
    """Present only synthetic persisted state to the general rehearsal driver."""

    def __init__(self, path, events):
        self.path = path
        self.events = events
        try:
            self.state = json.loads(path.read_bytes())
        except FileNotFoundError:
            raise RehearsalError("Тестовое хранилище не найдено.") from None

    def receiver_id(self):
        return self.state["receiver_id"]

    def read_receipts(self, first_id, hidden_id):
        self.events.append("read_receipts")
        first = self.state["chains"].get(first_id)
        hidden = self.state["hidden"]
        return first, hidden if hidden and hidden["id"] == hidden_id else None

    def apply_chain(self, chain, *, prior=None):
        self.events.append("apply_chain")
        source = chain["source"]["meal_id"]
        identifier = {"first": FIRST_ID, "second": SECOND_ID}[source]
        results = self.state["chains"]
        if identifier not in results:
            results[identifier] = {
                "receipt": {"id": f"receipt-{source}"},
                "meal": {"id": identifier, **chain["commands"]["meal"]},
                "debit": {"lot_id": f"lot-{source}", "grams": chain["commands"]["meal"]["grams"]},
                "stock": chain["stock"],
            }
            self.save_history_event()
        receipt = results[identifier]
        if prior is not None and prior != receipt:
            raise AssertionError("Replay must reference the stored receipt.")
        return receipt

    def apply_history(self, history):
        self.events.append("apply_history")
        if self.state["hidden"] is None:
            self.state["hidden"] = {"id": HIDDEN_ID, "revisions": history["revisions"]}
            self.save_history_event()
        return self.state["hidden"]

    def save_history_event(self):
        self.state["cursor"] = str(int(self.state["cursor"]) + 1)
        self.path.write_text(json.dumps(self.state))

    def snapshot(self, results, hidden, history):
        self.events.append("snapshot")
        return {key: self.state[key] for key in ("chains", "hidden", "cursor")}

    def read_original(self, original, target_id):
        self.events.append("read_original")
        return self.state["original"]

    def store_original(self, original, target_id):
        self.events.append("store_original")
        if self.state["original"] is None:
            self.state["original"] = {"meal_id": target_id, "bytes": original.data.hex()}
            self.path.write_text(json.dumps(self.state))
        return self.state["original"]


def run_phase(phase, directory):
    events = []

    def prepare(payload):
        events.append("prepare")
        plan = json.loads(payload)
        confirmed_at = (directory / "confirmed-time.txt").read_text()
        plan["chains"][1]["commands"]["meal"]["consumed_at"] = confirmed_at
        plan["original"] = Attachment("fixture-original", "first", "test.png", "image/png",
                                      sha256(ORIGINAL).hexdigest(), len(ORIGINAL), ORIGINAL)
        return plan

    @contextmanager
    def open_receiver(_plan):
        events.append("open_receiver")
        yield FileReceiver(directory / "receiver.json", events)

    payload = (directory / "export.json").read_bytes()
    checkpoint = directory / "checkpoint.json"
    operation = {"save": save_checkpoint, "resume": resume_checkpoint}[phase]
    try:
        operation(checkpoint, payload, prepare, open_receiver)
    except RehearsalError as error:
        print(json.dumps({"pid": getpid(), "events": events, "error": str(error)}))
        return 1
    print(json.dumps({"pid": getpid(), "events": events}))
    return 0


class UnifiedImportProcessRestartTests(TestCase):
    def setUp(self):
        self.folder = Path(self.enterContext(TemporaryDirectory()))
        self.checkpoint = self.folder / "checkpoint.json"
        self.receiver = self.folder / "receiver.json"
        self.export = self.folder / "export.json"
        self.confirmed_time = self.folder / "confirmed-time.txt"
        self.confirmed_time.write_text("2000-01-02T09:00:00Z")
        first, second = stock_chain("first"), stock_chain("second")
        second["stock"]["remaining_milli"] = 119_000
        self.export.write_text(json.dumps({
            "chains": [first, second],
            "history": {"source_record_id": "hidden", "revisions": [{"active": True}, {"active": True}, {"active": False}]},
        }))
        self.receiver.write_text(json.dumps({
            "receiver_id": RECEIVER_ID, "chains": {}, "hidden": None, "original": None, "cursor": "0",
        }))
        self.first_process = self.phase("save")

    def phase(self, phase, expected=0):
        result = subprocess.run([sys.executable, "-B", __file__, phase, str(self.folder)],
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, expected, result.stderr or result.stdout)
        return json.loads(result.stdout)

    def read_receiver(self):
        return json.loads(self.receiver.read_bytes())

    def assert_refused(self, message, events, phase="resume"):
        before = self.receiver.read_bytes() if self.receiver.exists() else None
        result = self.phase(phase, expected=1)
        self.assertIn(message, result["error"])
        self.assertEqual(events, result["events"])
        self.assertTrue(WRITES.isdisjoint(result["events"]))
        after = self.receiver.read_bytes() if self.receiver.exists() else None
        self.assertEqual(before, after)

    def test_completes_original_and_replays_both_chains_in_new_process(self):
        checkpoint = json.loads(self.checkpoint.read_bytes())
        self.assertEqual(set(checkpoint), {
            "version", "export_sha256", "plan_sha256", "snapshot_sha256", "first_sha256", "hidden_sha256",
            "receiver_id", "first_id", "hidden_id",
        })
        self.assertEqual(checkpoint["export_sha256"], sha256(self.export.read_bytes()).hexdigest())
        self.assertEqual(checkpoint["receiver_id"], RECEIVER_ID)
        self.assertEqual(checkpoint["first_id"], FIRST_ID)
        self.assertEqual(checkpoint["hidden_id"], HIDDEN_ID)
        self.assertLess(self.checkpoint.stat().st_size, 600)
        before = self.read_receiver()
        self.assertEqual(list(before["chains"]), [FIRST_ID])
        self.assertIsNone(before["original"])
        self.assertEqual(before["cursor"], "2")

        resumed = self.phase("resume")
        self.assertNotEqual(self.first_process["pid"], resumed["pid"])
        self.assertEqual(resumed["events"][:6],
                         ["prepare", "open_receiver", "read_receipts", "snapshot", "read_original", "apply_chain"])
        self.assertEqual(resumed["events"].count("apply_chain"), 4)
        final = self.read_receiver()
        self.assertEqual(list(final["chains"]), [FIRST_ID, SECOND_ID])
        self.assertEqual(final["chains"][FIRST_ID], before["chains"][FIRST_ID])
        self.assertEqual(final["hidden"], before["hidden"])
        self.assertEqual([chain["stock"]["remaining_milli"] for chain in final["chains"].values()], [179_000, 119_000])
        self.assertEqual(final["cursor"], "3")
        self.assertEqual(final["original"], {"meal_id": FIRST_ID, "bytes": ORIGINAL.hex()})

        self.assert_refused("Оригинал появился", ["prepare", "open_receiver", "read_receipts", "snapshot", "read_original"])

    def test_refuses_changed_export_bytes_before_reading_plan(self):
        self.export.write_bytes(self.export.read_bytes() + b"\n")
        self.assert_refused("Выгрузка отличается", [])

    def test_refuses_mutable_export_before_reading_plan_or_receiver(self):
        payload = bytearray(self.export.read_bytes())
        prepare, open_receiver = Mock(), Mock()
        for operation in (save_checkpoint, resume_checkpoint):
            with self.subTest(operation=operation.__name__):
                with self.assertRaisesRegex(RehearsalError, "неизменяемые байты"):
                    operation(self.checkpoint, payload, prepare, open_receiver)
        prepare.assert_not_called()
        open_receiver.assert_not_called()

    def test_refuses_changed_confirmed_plan_with_same_export(self):
        self.confirmed_time.write_text("2000-01-02T09:00:01Z")
        self.assert_refused("другой общий план", ["prepare"])

    def test_refuses_different_receiver_and_does_not_initialize_missing_receiver(self):
        self.receiver.write_text(json.dumps({**self.read_receiver(), "receiver_id": OTHER_RECEIVER_ID}))
        self.assert_refused("другой тестовый получатель", ["prepare", "open_receiver"])
        self.receiver.unlink()
        self.assert_refused("Тестовое хранилище не найдено", ["prepare", "open_receiver"])

    def test_refuses_changed_receipt_and_changed_checkpoint_state(self):
        saved = self.read_receiver()
        changed = self.read_receiver()
        changed["chains"][FIRST_ID]["debit"]["grams"] += 1
        self.receiver.write_text(json.dumps(changed))
        self.assert_refused("Квитанции получателя отличаются", ["prepare", "open_receiver", "read_receipts"])
        self.receiver.write_text(json.dumps({**saved, "cursor": "3"}))
        self.assert_refused("Состояние получателя на контрольной точке изменилось",
                            ["prepare", "open_receiver", "read_receipts", "snapshot", "read_original"])
        original = {"meal_id": FIRST_ID, "bytes": ORIGINAL.hex()}
        self.receiver.write_text(json.dumps({**saved, "original": original}))
        self.assert_refused("Оригинал появился", ["prepare", "open_receiver", "read_receipts", "snapshot", "read_original"])

    def test_refuses_malformed_checkpoint_and_repeated_start(self):
        raw = self.checkpoint.read_bytes()
        for malformed in (raw[:-1], raw.replace(b'"version":1', b'"version":true'),
                          raw.replace(b'"version":1', b'"version":2'),
                          raw.replace(b'"version":1', b'"version":1,"version":1')):
            with self.subTest(malformed=malformed):
                self.assertNotEqual(raw, malformed)
                self.checkpoint.write_bytes(malformed)
                self.assert_refused("корректную контрольную точку", [])
        self.checkpoint.write_bytes(raw)
        self.assert_refused("Контрольная точка уже существует", [], phase="save")
        self.assertEqual(raw, self.checkpoint.read_bytes())


if __name__ == "__main__":
    sys.exit(run_phase(sys.argv[1], Path(sys.argv[2])))
