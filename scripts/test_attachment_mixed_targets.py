"""Synthetic originals bound to distinct target types sharing one ID."""
from base64 import b64encode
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
from test_attachment_batch import batch_zip
from test_audit_attachment_rehearsal import fixture, PRIVATE


def mixed_fixture():
    doc = fixture()
    target = PRIVATE + '-same-id'
    doc['tables']['records'] = [{'id': target, 'kind': 'meal', 'active': 1}]
    for table in ('nutrition_products', 'nutrition_purchases', 'nutrition_batches'):
        doc['tables'][table] = [{'id': target}]
    doc['tables']['nutrition_consumptions'] = [{'id': target, 'record_id': target}]
    base, original = doc['tables']['private_attachments'][0], doc['attachments'][0]
    doc['tables']['private_attachments'] = []
    doc['attachments'] = []
    for kind in ('record', 'product', 'purchase', 'batch', 'consumption'):
        identity = PRIVATE + '-' + kind
        data = ('synthetic-' + kind).encode()
        checksum = sha256(data).hexdigest()
        doc['tables']['private_attachments'].append({**base, 'id': identity, 'target_kind': kind,
                                                    'target_id': target, 'byte_count': len(data), 'sha256': checksum})
        doc['attachments'].append({**original, 'id': identity, 'base64': b64encode(data).decode(), 'sha256': checksum})
    return doc


class MixedTargetTests(unittest.TestCase):
    def test_json_zip_replay_restore_and_strict_legacy_mode(self):
        doc = mixed_fixture()
        with TemporaryDirectory() as directory:
            work = Path(directory); plain, zipped = work / 'export.json', work / 'export.zip'
            plain.write_text(json.dumps(doc), encoding='utf-8')
            reordered = json.loads(json.dumps(doc)); reordered['attachments'].reverse()
            zipped.write_bytes(batch_zip(reordered))
            a = rehearsal.attachments_from_file(plain, mixed_targets=True)
            b = rehearsal.attachments_from_file(zipped, mixed_targets=True)
            self.assertEqual({x.source_id: x for x in a}, {x.source_id: x for x in b})
            self.assertEqual({x.target_kind for x in a}, {'record', 'product', 'purchase', 'batch', 'consumption'})
            self.assertEqual({x.target_id for x in a}, {PRIVATE + '-same-id'})
            result = rehearsal.rehearse_batch(a, mixed_targets=True, verify_backup_restore=True)
            self.assertEqual((result['stored_files'], result['stored_links']), (5, 5))
            self.assertTrue(result['idempotent_replay']); self.assertTrue(result['verified_after_restore'])
            with self.assertRaises(AuditError): rehearsal.attachments_from_file(plain)
            script = Path(__file__).with_name('rehearse_attachment_import.py')
            for path in (plain, zipped):
                original = path.read_bytes()
                proc = subprocess.run([sys.executable, script, path, '--batch', '--mixed-targets', '--verify-backup-restore'],
                                      env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=10)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                report = json.loads(proc.stdout)
                self.assertEqual((report['stored_files'], report['stored_links']), (5, 5))
                self.assertTrue(report['idempotent_replay']); self.assertTrue(report['verified_after_restore'])
                for secret in (PRIVATE, str(path), *(x.digest for x in a), *(b64encode(x.data).decode() for x in a)):
                    self.assertNotIn(secret, proc.stdout + proc.stderr)
                self.assertEqual(path.read_bytes(), original)
                self.assertEqual(set(work.iterdir()), {plain, zipped})

    def test_invalid_targets_rejected_before_storage(self):
        cases = {}
        doc = mixed_fixture(); doc['tables']['private_attachments'][-1]['target_id'] = 'missing'; cases['missing'] = doc
        doc = mixed_fixture(); doc['tables']['nutrition_products'].append(dict(doc['tables']['nutrition_products'][0])); cases['duplicate'] = doc
        doc = mixed_fixture(); doc['tables']['private_attachments'][-1]['target_kind'] = 'unknown'; cases['unknown'] = doc
        doc = mixed_fixture(); doc['tables']['records'][0]['active'] = 0; cases['inactive'] = doc
        doc = mixed_fixture(); doc['tables']['nutrition_consumptions'][0]['record_id'] = 'missing'; cases['consumption_meal'] = doc
        with TemporaryDirectory() as directory:
            path = Path(directory) / (PRIVATE + '.json')
            script = Path(__file__).with_name('rehearse_attachment_import.py')
            for name, doc in cases.items():
                with self.subTest(case=name):
                    path.write_text(json.dumps(doc), encoding='utf-8')
                    with patch('rehearse_attachment_import.open_storage') as storage:
                        with self.assertRaises(AuditError): rehearsal.attachments_from_file(path, mixed_targets=True)
                        storage.assert_not_called()
                    proc = subprocess.run([sys.executable, script, path, '--batch', '--mixed-targets', '--verify-backup-restore'],
                                          env={**os.environ, 'TMPDIR': directory}, capture_output=True, text=True, timeout=10)
                    self.assertEqual((proc.returncode, proc.stdout), (1, ''))
                    self.assertTrue(proc.stderr)
                    self.assertNotIn(PRIVATE, proc.stderr); self.assertNotIn(str(path), proc.stderr)
                    self.assertEqual(list(Path(directory).iterdir()), [path])


if __name__ == '__main__':
    unittest.main()
