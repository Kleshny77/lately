"""Synthetic interruption and atomic resume of mixed attachment batches."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from dataclasses import replace
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Barrier
import unittest
from unittest.mock import patch

from audit_prime_meals import AuditError
import rehearse_attachment_import as rehearsal
from test_attachment_mixed_targets import mixed_fixture
from test_attachment_batch import batch_zip
from test_audit_attachment_rehearsal import PRIVATE


def setup(directory):
    path = Path(directory) / 'export.json'
    path.write_text(json.dumps(mixed_fixture()), encoding='utf-8')
    items = rehearsal.attachments_from_file(path, mixed_targets=True)
    db_path = Path(directory) / 'storage.sqlite3'
    with closing(rehearsal.open_storage(db_path)) as db:
        db.executescript(rehearsal.CREATE_STORAGE)
        with db:
            db.executemany('INSERT INTO meal_targets VALUES (?)', [(key,) for key in {a.target_key(mixed_targets=True) for a in items}])
    return items, db_path


class AttachmentResumeTests(unittest.TestCase):
    def test_conflict_in_last_existing_row_prevents_first_missing_insert(self):
        with TemporaryDirectory() as directory:
            items, path = setup(directory)
            with closing(rehearsal.open_storage(path)) as db:
                last = items[-1]
                wrong = replace(last, target_kind=items[0].target_kind, meal_source_id=items[0].target_id)
                rehearsal.save_original(db, wrong, mixed_targets=True)
                before = db.execute('SELECT * FROM stored_files ORDER BY id').fetchall()
                with patch('rehearse_attachment_import.save_original_in_transaction') as save:
                    with self.assertRaises(AuditError): rehearsal.resume_batch(db, items, mixed_targets=True)
                    save.assert_not_called()
                self.assertEqual(db.execute('SELECT * FROM stored_files ORDER BY id').fetchall(), before)

    def test_second_insert_failure_rolls_back_first(self):
        with TemporaryDirectory() as directory:
            items, path = setup(directory)
            with closing(rehearsal.open_storage(path)) as db:
                db.execute("CREATE TRIGGER reject_second BEFORE INSERT ON stored_files WHEN NEW.source_id = '" + items[1].source_id.replace("'", "''") + "' BEGIN SELECT RAISE(ABORT, 'synthetic'); END")
                db.commit()
                with self.assertRaises((sqlite3.Error, AuditError)): rehearsal.resume_batch(db, items, mixed_targets=True)
                self.assertEqual(db.execute('SELECT count(*) FROM stored_files').fetchone()[0], 0)

    def test_two_connections_return_same_ids(self):
        with TemporaryDirectory() as directory:
            items, path = setup(directory); barrier = Barrier(2)
            def run():
                with closing(rehearsal.open_storage(path)) as db:
                    barrier.wait(timeout=5)
                    return rehearsal.resume_batch(db, items, mixed_targets=True)
            with ThreadPoolExecutor(max_workers=2) as executor:
                futures = [executor.submit(run) for _ in range(2)]
                a, b = [f.result(timeout=15) for f in futures]
            self.assertEqual(a, b); self.assertEqual(set(a), {x.source_id for x in items})
            with closing(rehearsal.open_storage(path)) as db:
                self.assertEqual(db.execute('SELECT count(*) FROM stored_files').fetchone()[0], len(items))
                rehearsal.verify_batch_replay(db, items, a, mixed_targets=True)

    def test_existing_transaction_is_not_committed_or_rolled_back(self):
        with TemporaryDirectory() as directory:
            items, path = setup(directory)
            with closing(rehearsal.open_storage(path)) as db:
                db.execute('CREATE TABLE external_marker (value TEXT)'); db.commit()
                db.execute('BEGIN'); db.execute("INSERT INTO external_marker VALUES ('pending')")
                try:
                    rehearsal.resume_batch(db, items, mixed_targets=True)
                except (sqlite3.Error, AuditError):
                    pass
                self.assertTrue(db.in_transaction)
                self.assertEqual(db.execute('SELECT value FROM external_marker').fetchall(), [('pending',)])
                db.rollback()
                self.assertEqual(db.execute('SELECT count(*) FROM external_marker').fetchone()[0], 0)

    def test_cli_interrupt_json_zip_and_invalid_boundaries(self):
        doc = mixed_fixture(); script = Path(__file__).with_name('rehearse_attachment_import.py')
        with TemporaryDirectory() as directory:
            work = Path(directory)
            for ext, raw in [('json', json.dumps(doc).encode()), ('zip', batch_zip(doc))]:
                path = work / (PRIVATE + '.' + ext); path.write_bytes(raw)
                base = [sys.executable, script, path, '--batch', '--mixed-targets', '--verify-backup-restore', '--interrupt-after']
                for n in ('1', '4', '5'):
                    with self.subTest(ext=ext, n=n):
                        result = subprocess.run(base + [n], env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=15)
                        self.assertEqual(result.returncode, 0, result.stderr)
                        report = json.loads(result.stdout)
                        self.assertEqual((report['stored_files'], report['stored_links']), (5, 5))
                        self.assertTrue(report['idempotent_replay']); self.assertTrue(report['verified_after_restore'])
                        self.assertEqual(report['interrupted_after'], int(n))
                        self.assertEqual(report['resumed_new_files'], 5 - int(n))
                        self.assertTrue(report['verified_after_resume'])
                        self.assertNotIn(PRIVATE, result.stdout + result.stderr)
                        self.assertEqual(path.read_bytes(), raw); self.assertEqual(list(work.iterdir()), [path])
                for n in ('-1', '0', '6', 'abc'):
                    with self.subTest(ext=ext, invalid=n):
                        result = subprocess.run(base + [n], env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=15)
                        self.assertNotEqual(result.returncode, 0); self.assertEqual(result.stdout, '')
                        self.assertNotIn(PRIVATE, result.stderr)
                        self.assertEqual(path.read_bytes(), raw); self.assertEqual(list(work.iterdir()), [path])
                path.unlink()


if __name__ == '__main__':
    unittest.main()
