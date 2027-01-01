"""Synthetic multi-original import and backup rehearsal checks."""
from base64 import b64decode, b64encode
from hashlib import sha256
import json
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from audit_prime_meals import AuditError
import rehearse_attachment_import as rehearsal
from test_audit_attachment_rehearsal import fixture, PRIVATE
from contextlib import closing
import sqlite3
from io import BytesIO
from zipfile import ZipFile, ZIP_DEFLATED


def batch_fixture():
    doc = fixture()
    base = doc['tables']['private_attachments'][0]
    first = doc['attachments'][0]
    meal2 = PRIVATE + '-meal-two'
    doc['tables']['records'].append({'id': meal2, 'kind': 'meal', 'active': 1})
    for suffix, target, payload in [('two', base['target_id'], b'\x00fixture\xfe\xff'), ('three', meal2, b'synthetic other')]:
        identity = PRIVATE + '-' + suffix
        digest = sha256(payload).hexdigest()
        doc['tables']['private_attachments'].append({**base, 'id': identity, 'target_id': target, 'byte_count': len(payload), 'sha256': digest})
        doc['attachments'].append({**first, 'id': identity, 'base64': b64encode(payload).decode(), 'sha256': digest})
    return doc


def batch_zip(doc):
    manifest = json.loads(json.dumps(doc))
    stream = BytesIO()
    with ZipFile(stream, 'w', ZIP_DEFLATED) as archive:
        for row in manifest['attachments']:
            data = b64decode(row.pop('base64'))
            row['archive_path'] = 'attachments/' + sha256(row['id'].encode()).hexdigest() + '.png'
            archive.writestr(row['archive_path'], data)
        archive.writestr('prime.json', json.dumps(manifest))
    return stream.getvalue()


class AttachmentBatchTests(unittest.TestCase):
    def test_batch_json_zip_order_replay_and_restore(self):
        doc = batch_fixture()
        with TemporaryDirectory() as directory:
            work = Path(directory)
            json_path, zip_path = work / 'export.json', work / 'export.zip'
            json_path.write_text(json.dumps(doc), encoding='utf-8')
            reordered = json.loads(json.dumps(doc)); reordered['attachments'].reverse()
            zip_path.write_bytes(batch_zip(reordered))
            first = rehearsal.attachments_from_file(json_path)
            second = rehearsal.attachments_from_file(zip_path)
            self.assertEqual(len(first), 3)
            self.assertEqual({a.source_id: a for a in first}, {a.source_id: a for a in second})
            self.assertEqual(len({a.source_id for a in first}), 3)
            self.assertEqual(len({a.meal_source_id for a in first}), 2)
            self.assertEqual(first[0].data, first[1].data)
            report = rehearsal.rehearse_batch(first, verify_backup_restore=True)
            self.assertEqual(report['stored_files'], 3)
            self.assertEqual(report['stored_links'], 3)
            self.assertTrue(report['idempotent_replay'])
            self.assertTrue(report['verified_after_restore'])
            script = Path(__file__).with_name('rehearse_attachment_import.py')
            for path in (json_path, zip_path):
                original = path.read_bytes()
                result = subprocess.run([sys.executable, script, path, '--batch', '--verify-backup-restore'],
                                        env={**os.environ, 'TMPDIR': str(work)}, capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 0, result.stderr)
                output = json.loads(result.stdout)
                self.assertEqual(output['stored_files'], 3)
                self.assertEqual(output['stored_links'], 3)
                self.assertTrue(output['idempotent_replay'])
                self.assertTrue(output['verified_after_restore'])
                for secret in (PRIVATE, str(path), *(a.digest for a in first), *(b64encode(a.data).decode() for a in first)):
                    self.assertNotIn(secret, result.stdout + result.stderr)
                self.assertEqual(path.read_bytes(), original)
                self.assertEqual(set(work.iterdir()), {json_path, zip_path})

    def test_batch_invalid_last_duplicate_and_ambiguous_rejected_before_writes(self):
        cases = {}
        doc = batch_fixture(); doc['attachments'][-1]['base64'] = b64encode(b'wrong').decode(); cases['last'] = doc
        doc = batch_fixture(); doc['attachments'][-1]['id'] = doc['attachments'][0]['id']; cases['duplicate'] = doc
        doc = batch_fixture(); doc['tables']['records'].append(dict(doc['tables']['records'][-1])); cases['target'] = doc
        with TemporaryDirectory() as directory:
            path = Path(directory) / (PRIVATE + '.json')
            script = Path(__file__).with_name('rehearse_attachment_import.py')
            for name, doc in cases.items():
                with self.subTest(case=name):
                    path.write_text(json.dumps(doc), encoding='utf-8')
                    with patch('rehearse_attachment_import.open_storage') as storage:
                        with self.assertRaises(AuditError): rehearsal.attachments_from_file(path)
                        storage.assert_not_called()
                    result = subprocess.run([sys.executable, script, path, '--batch', '--verify-backup-restore'],
                                            env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=10)
                    self.assertEqual((result.returncode, result.stdout), (1, ''))
                    self.assertTrue(result.stderr)
                    self.assertNotIn(PRIVATE, result.stderr)
                    self.assertNotIn(str(path), result.stderr)
                    self.assertEqual(list(Path(directory).iterdir()), [path])

    def test_damaged_final_backup_rejected_before_first_replay(self):
        doc = batch_fixture()
        for case in ("wrong_meal", "wrong_bytes"):
            with self.subTest(case=case), TemporaryDirectory() as directory:
                work = Path(directory)
                path = work / "export.json"; path.write_text(json.dumps(doc), encoding="utf-8")
                attachments = rehearsal.attachments_from_file(path)
                archive = work / "archive.sqlite3"
                with closing(rehearsal.open_storage(work / "source.sqlite3")) as connection:
                    connection.executescript(rehearsal.CREATE_STORAGE)
                    with connection:
                        connection.executemany("INSERT INTO meal_targets VALUES (?)", [(target,) for target in {a.meal_source_id for a in attachments}])
                    ids = {a.source_id: rehearsal.save_original(connection, a) for a in attachments}
                    rehearsal.backup_database(connection, archive)
                last = attachments[-1]
                with closing(sqlite3.connect(archive)) as connection, connection:
                    if case == "wrong_meal":
                        other = next(a.meal_source_id for a in attachments if a.meal_source_id != last.meal_source_id)
                        connection.execute("UPDATE stored_files SET meal_source_id=? WHERE source_id=?", (other, last.source_id))
                    else:
                        changed = bytes([last.data[0] ^ 1]) + last.data[1:]
                        connection.execute("UPDATE stored_files SET content=? WHERE source_id=?", (changed, last.source_id))
                before = archive.read_bytes()
                with patch("rehearse_attachment_import.save_original") as replay:
                    with self.assertRaises(AuditError):
                        rehearsal.restore_batch_and_verify(archive, work / "restored.sqlite3", attachments, ids)
                    replay.assert_not_called()
                self.assertEqual(archive.read_bytes(), before)

    def test_batch_size_limits_before_storage(self):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "export.zip"; path.write_bytes(batch_zip(batch_fixture()))
            attachments = rehearsal.attachments_from_file(path)
            largest = max(a.size for a in attachments)
            total = sum(a.size for a in attachments)
            for field, limit in (("MAX_ORIGINAL_BYTES", largest - 1), ("MAX_BATCH_BYTES", total - 1)):
                with self.subTest(limit=field), patch.object(rehearsal, field, limit), patch("rehearse_attachment_import.open_storage") as storage:
                    with self.assertRaises(AuditError): rehearsal.rehearse_batch(attachments, verify_backup_restore=True)
                    storage.assert_not_called()
            with patch.object(rehearsal, "MAX_ORIGINAL_BYTES", largest), patch.object(rehearsal, "MAX_BATCH_BYTES", total):
                report = rehearsal.rehearse_batch(attachments, verify_backup_restore=True)
                self.assertEqual(report["stored_files"], 3)

    def test_single_cli_remains_available_without_batch(self):
        with TemporaryDirectory() as directory:
            path = Path(directory) / 'one.json'; path.write_text(json.dumps(fixture()), encoding='utf-8')
            result = subprocess.run([sys.executable, Path(__file__).with_name('rehearse_attachment_import.py'), path, '--verify-backup-restore'],
                                    env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=10)
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads(result.stdout)
            self.assertEqual((report['stored_files'], report['stored_links']), (1, 1))
            self.assertTrue(report['verified_after_restore'])
            self.assertNotIn(PRIVATE, result.stdout + result.stderr)


if __name__ == '__main__':
    unittest.main()
