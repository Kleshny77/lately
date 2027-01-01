"""Check attachment storage rehearsal with a synthetic JSON export and SQLite."""

from base64 import b64encode
from contextlib import closing
from dataclasses import replace
from hashlib import sha256
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from io import BytesIO
from zipfile import ZipFile, ZIP_DEFLATED
import rehearse_attachment_import as rehearsal
from unittest.mock import patch

from audit_prime_meals import AuditError
from rehearse_attachment_import import (
    CREATE_STORAGE, READ_ORIGINAL, attachment_for_rehearsal, backup_database,
    open_storage, rehearse, restore_and_verify, save_original,
)


PRIVATE = "synthetic-private-attachment"
DATA = b"\x00fixture\xfe\xff"
DIGEST = sha256(DATA).hexdigest()


def fixture():
    metadata = {
        "id": PRIVATE + "-id", "target_kind": "record", "target_id": PRIVATE + "-meal",
        "name": "Снимок 🙂.png", "mime_type": "image/png", "byte_count": len(DATA), "sha256": DIGEST,
    }
    return {
        "schema_version": 1, "scope": "all", "includes": {"originals": True},
        "tables": {
            "private_attachments": [metadata],
            "records": [{"id": metadata["target_id"], "kind": "meal", "active": 1}],
        },
        "attachments": [{
            "id": metadata["id"], "name": metadata["name"], "mime_type": metadata["mime_type"],
            "base64": b64encode(DATA).decode("ascii"), "sha256": DIGEST,
        }],
    }


def make_archive(directory, attachment):
    database = directory / "attachments.sqlite3"
    archive = directory / "backup.sqlite3"
    with closing(open_storage(database)) as connection:
        connection.executescript(CREATE_STORAGE)
        with connection:
            connection.execute("INSERT INTO meal_targets VALUES (?)", (attachment.meal_source_id,))
        stored_id = save_original(connection, attachment)
        backup_database(connection, archive)
    database.unlink()
    return archive, stored_id


def zip_fixture(document, data=DATA, extra=()):
    manifest = json.loads(json.dumps(document))
    original = manifest["attachments"][0]
    original.pop("base64", None)
    original["archive_path"] = "attachments/" + sha256(original["id"].encode()).hexdigest() + ".png"
    for row in manifest["attachments"][1:]:
        row.pop("base64", None)
        row["archive_path"] = "attachments/" + sha256(row["id"].encode()).hexdigest() + ".png"
    stream = BytesIO()
    with ZipFile(stream, "w", ZIP_DEFLATED) as archive:
        archive.writestr("prime.json", json.dumps(manifest))
        archive.writestr(original["archive_path"], data)
        for name, content in extra:
            archive.writestr(name, content)
    return stream.getvalue()


class AttachmentRehearsalTests(unittest.TestCase):
    def test_json_and_zip_load_identical_original_and_cli_restore(self):
        document = fixture()
        with TemporaryDirectory() as directory:
            work = Path(directory)
            json_path, zip_path = work / "synthetic.json", work / "synthetic.zip"
            json_path.write_text(json.dumps(document), encoding="utf-8")
            zip_path.write_bytes(zip_fixture(document))
            expected = attachment_for_rehearsal(document)
            self.assertEqual(rehearsal.attachment_from_file(json_path), expected)
            self.assertEqual(rehearsal.attachment_from_file(zip_path), expected)
            self.assertEqual((expected.data, expected.name, expected.meal_source_id),
                             (DATA, document["attachments"][0]["name"], document["tables"]["records"][0]["id"]))
            script = Path(__file__).with_name("rehearse_attachment_import.py")
            for path in (json_path, zip_path):
                before = path.read_bytes()
                result = subprocess.run([sys.executable, script, path, "--verify-backup-restore"],
                                        env={**os.environ, "TMPDIR": str(work)}, capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, 0, result.stderr)
                report = json.loads(result.stdout)
                self.assertIs(report["verified_after_restore"], True)
                for secret in (PRIVATE, DIGEST, str(path), b64encode(DATA).decode()):
                    self.assertNotIn(secret, result.stdout + result.stderr)
                self.assertEqual(path.read_bytes(), before)
                self.assertEqual(set(work.iterdir()), {json_path, zip_path})

    def test_invalid_zip_rejected_before_storage_without_private_output(self):
        cases = {}
        doc = fixture()
        cases["corrupt"] = zip_fixture(doc, b"X" + DATA[1:])
        cases["extra"] = zip_fixture(doc, extra=[("attachments/" + sha256(b"extra").hexdigest() + ".png", b"extra")])
        doc = fixture(); doc["tables"]["private_attachments"][0]["target_id"] = "wrong"
        cases["target"] = zip_fixture(doc)
        for field in ("name", "mime_type"):
            doc = fixture(); doc["attachments"][0][field] = PRIVATE + "-mismatch"
            cases[field] = zip_fixture(doc)
        doc = fixture()
        doc["tables"]["private_attachments"].append({**doc["tables"]["private_attachments"][0], "id": "second"})
        doc["attachments"].append({**doc["attachments"][0], "id": "second", "archive_path": "attachments/" + sha256(b"second").hexdigest() + ".png"})
        doc["attachments"][1].pop("base64")
        cases["multiple"] = zip_fixture(doc, extra=[("attachments/" + sha256(b"second").hexdigest() + ".png", DATA)])
        cases["truncated"] = zip_fixture(fixture())[:-20]
        oversized = b"x" * (8 * 1024 * 1024 + 1)
        doc = fixture()
        for row in (doc["tables"]["private_attachments"][0], doc["attachments"][0]):
            row["sha256"] = sha256(oversized).hexdigest()
        doc["tables"]["private_attachments"][0]["byte_count"] = len(oversized)
        doc["attachments"][0]["base64"] = b64encode(oversized).decode()
        cases["oversized"] = zip_fixture(doc, oversized)
        script = Path(__file__).with_name("rehearse_attachment_import.py")
        with TemporaryDirectory() as directory:
            work = Path(directory)
            for name, packed in cases.items():
                with self.subTest(case=name):
                    path = work / (PRIVATE + ".zip"); path.write_bytes(packed)
                    with patch("rehearse_attachment_import.open_storage") as storage:
                        with self.assertRaises(AuditError):
                            rehearsal.attachment_from_file(path)
                        storage.assert_not_called()
                    result = subprocess.run([sys.executable, script, path, "--verify-backup-restore"],
                                            env={**os.environ, "TMPDIR": str(work)}, capture_output=True, text=True, timeout=5)
                    self.assertEqual((result.returncode, result.stdout), (1, ""))
                    self.assertTrue(result.stderr)
                    for secret in (PRIVATE, DIGEST, str(path), b64encode(DATA).decode()):
                        self.assertNotIn(secret, result.stderr)
                    self.assertEqual(path.read_bytes(), packed)
                    self.assertEqual(list(work.iterdir()), [path])
                    path.unlink()

    def test_round_trip_reopen_and_repeat(self):
        source = fixture()
        self.assertEqual(rehearse(source), {
            "schema_version": 1, "scope": "all", "stored_files": 1, "stored_links": 1,
            "verified_bytes": len(DATA), "idempotent_replay": True, "verified_after_reopen": True,
        })
        verified = attachment_for_rehearsal(source)
        self.assertEqual((verified.data, verified.name, verified.mime_type), (DATA, "Снимок 🙂.png", "image/png"))

    def test_restores_original_id_and_bytes_from_independent_backup(self):
        attachment = attachment_for_rehearsal(fixture())
        with TemporaryDirectory() as directory:
            work = Path(directory)
            archive, stored_id = make_archive(work, attachment)
            archived_bytes = archive.read_bytes()
            restored = work / "restored.sqlite3"
            self.assertGreaterEqual(restore_and_verify(archive, restored, attachment, stored_id), 0)
            self.assertEqual(archive.read_bytes(), archived_bytes)
            with closing(open_storage(restored)) as connection:
                self.assertEqual(connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone(),
                                 (stored_id, *attachment.values()))
                self.assertEqual(connection.execute("SELECT source_id FROM meal_targets").fetchall(),
                                 [(attachment.meal_source_id,)])

    def test_rejects_archive_with_changed_bytes_or_missing_link_before_replay(self):
        attachment = attachment_for_rehearsal(fixture())
        for sql, values, message in (
            ("UPDATE stored_files SET content = ?", (b"\x01" + DATA[1:],), "расходятся с источником"),
            ("DELETE FROM meal_targets", (), "одна связь"),
            ("UPDATE stored_files SET id = id + 1", (), "расходятся с источником"),
        ):
            with self.subTest(sql=sql), TemporaryDirectory() as directory:
                work = Path(directory)
                archive, stored_id = make_archive(work, attachment)
                with closing(sqlite3.connect(archive)) as connection, connection:
                    connection.execute("PRAGMA foreign_keys = OFF")
                    connection.execute(sql, values)
                damaged_bytes = archive.read_bytes()
                with patch("rehearse_attachment_import.save_original") as replay, self.assertRaisesRegex(AuditError, message):
                    restore_and_verify(archive, work / "restored.sqlite3", attachment, stored_id)
                replay.assert_not_called()
                self.assertEqual(archive.read_bytes(), damaged_bytes)

    def test_rejects_partial_metadata_only_missing_multiple_or_corrupt_originals(self):
        for case in ("partial", "metadata-only", "missing", "multiple", "corrupt", "digest"):
            source = fixture()
            if case == "partial":
                source["scope"] = "period_with_related_context"
            elif case == "metadata-only":
                source["includes"]["originals"] = False
                source["attachments"] = []
            elif case == "missing":
                source["attachments"] = []
            elif case == "multiple":
                metadata = source["tables"]["private_attachments"]
                metadata.append({**metadata[0], "id": "second-id"})
                source["attachments"].append({**source["attachments"][0], "id": "second-id"})
            elif case == "corrupt":
                source["attachments"][0]["base64"] = b64encode(b"\x01" + DATA[1:]).decode("ascii")
            else:
                source["attachments"][0]["sha256"] = "0" * 64
            with self.subTest(case=case), self.assertRaises(AuditError):
                rehearse(source)

    def test_requires_exactly_one_matching_active_meal_and_text_metadata(self):
        for target in (
            {"target_kind": "product"}, {"target_id": "wrong"}, {"target_id": ""},
            {"name": 1}, {"mime_type": None}, {"name": "\ud800"},
        ):
            source = fixture()
            source["tables"]["private_attachments"][0].update(target)
            with self.subTest(target=target), self.assertRaises(AuditError):
                rehearse(source)
        for fields in ({"kind": "journal"}, {"active": 0}, {"active": True}):
            source = fixture()
            source["tables"]["records"][0].update(fields)
            with self.subTest(record=fields), self.assertRaises(AuditError):
                rehearse(source)
        source = fixture()
        source["tables"]["records"].append(dict(source["tables"]["records"][0]))
        with self.assertRaises(AuditError):
            rehearse(source)

    def test_original_metadata_must_be_present_and_match(self):
        for field in ("name", "mime_type"):
            source = fixture()
            source["attachments"][0][field] = PRIVATE
            with self.subTest(field=field), self.assertRaises(AuditError):
                rehearse(source)
            del source["attachments"][0][field]
            with self.subTest(missing=field), self.assertRaises(AuditError):
                rehearse(source)

    def test_failed_links_and_conflicting_replays_preserve_sqlite_rows(self):
        attachment = attachment_for_rehearsal(fixture())
        with TemporaryDirectory() as directory, closing(open_storage(Path(directory) / "scratch.sqlite3")) as connection:
            connection.executescript(CREATE_STORAGE)
            with self.assertRaises(sqlite3.IntegrityError):
                save_original(connection, attachment)
            self.assertEqual(connection.execute("SELECT count(*) FROM stored_files").fetchone()[0], 0)
            with connection:
                connection.executemany("INSERT INTO meal_targets VALUES (?)",
                                       [(attachment.meal_source_id,), ("alternate-meal",)])
            storage_id = save_original(connection, attachment)
            initial = (storage_id, *attachment.values())
            for conflicting in (
                replace(attachment, meal_source_id="alternate-meal"),
                replace(attachment, name="Другой снимок.png"),
                replace(attachment, mime_type="image/jpeg"),
                replace(attachment, data=b"a", digest=sha256(b"a").hexdigest(), size=1),
            ):
                with self.assertRaisesRegex(AuditError, "другими данными"):
                    save_original(connection, conflicting)
                row = connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone()
                self.assertEqual(row, initial)
            self.assertEqual(save_original(connection, attachment), storage_id)
            self.assertEqual(connection.execute("SELECT count(*) FROM stored_files").fetchone()[0], 1)

    def test_cli_cleans_its_directory_preserves_input_and_prints_only_aggregates(self):
        script = Path(__file__).with_name("rehearse_attachment_import.py")
        with TemporaryDirectory() as directory:
            work = Path(directory)
            path = work / f"{PRIVATE}.json"
            document = fixture()
            original = json.dumps(document)
            path.write_text(original, encoding="utf-8")
            command = [sys.executable, script, path]
            env = {**os.environ, "TMPDIR": str(work)}
            for flags in ([], ["--verify-backup-restore"]):
                with self.subTest(flags=flags):
                    result = subprocess.run(command + flags, env=env, capture_output=True, text=True, timeout=5)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    report = json.loads(result.stdout)
                    if flags:
                        self.assertIs(report.pop("verified_after_restore"), True)
                        elapsed = report.pop("restore_and_verify_ms")
                        self.assertIn(type(elapsed), (int, float))
                        self.assertGreaterEqual(elapsed, 0)
                    self.assertEqual(report, rehearse(document))
                    for sensitive in (PRIVATE, DIGEST, document["attachments"][0]["base64"], str(path)):
                        self.assertNotIn(sensitive, result.stdout + result.stderr)
                    self.assertEqual(path.read_text(encoding="utf-8"), original)
                    self.assertEqual(list(work.iterdir()), [path])

            document["tables"]["records"][0]["active"] = 0
            path.write_text(json.dumps(document), encoding="utf-8")
            result = subprocess.run(command + ["--verify-backup-restore"],
                                    env=env, capture_output=True, text=True, timeout=5)
            self.assertEqual((result.returncode, result.stdout), (1, ""))
            self.assertTrue(result.stderr)
            self.assertNotIn(PRIVATE, result.stderr)
            self.assertEqual(list(work.iterdir()), [path])
