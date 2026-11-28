"""Validate attachment coverage, integrity, and aggregate-only output."""

from base64 import b64encode
from hashlib import sha256
import json
from pathlib import Path
from shutil import copyfile
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

from audit_attachments import audit
from audit_prime_meals import AuditError


PRIVATE = "synthetic-private-value"


def export(includes_originals=True, payloads=(b"a", b"hello")):
    metadata = []
    originals = []
    for index, data in enumerate(payloads):
        shared = {"id": f"{PRIVATE}-{index}", "name": PRIVATE, "sha256": sha256(data).hexdigest()}
        metadata.append({**shared, "byte_count": len(data), "target_kind": None})
        if includes_originals:
            originals.append({**shared, "base64": b64encode(data).decode("ascii"), "mime_type": {}})
    return {
        "schema_version": 1, "scope": "all", "includes": {"originals": includes_originals},
        "tables": {"private_attachments": metadata}, "attachments": originals,
    }


class AttachmentAuditTests(unittest.TestCase):
    def test_originals_and_metadata_only_have_distinct_coverage(self):
        report = audit(export(True))
        self.assertEqual(report, {
            "schema_version": 1, "scope": "all", "includes_originals": True,
            "metadata_count": 2, "declared_bytes": 6, "verified_original_count": 2, "verified_bytes": 6,
        })
        self.assertEqual(audit(export(False)), {
            **report, "includes_originals": False, "verified_original_count": 0, "verified_bytes": 0,
        })

    def test_empty_export_keeps_declared_mode(self):
        for mode in (False, True):
            with self.subTest(mode=mode):
                self.assertEqual(audit(export(mode, ())), {
                    "schema_version": 1, "scope": "all", "includes_originals": mode,
                    "metadata_count": 0, "declared_bytes": 0, "verified_original_count": 0, "verified_bytes": 0,
                })

    def test_stable_result_for_equal_hashes_with_distinct_ids(self):
        source = export(True, (b"a", b"a"))
        source["attachments"][1]["sha256"] = source["attachments"][1]["sha256"].upper()
        initial = audit(source)
        self.assertEqual((initial["verified_original_count"], initial["verified_bytes"]), (2, 2))
        source["attachments"].reverse()
        source["tables"]["private_attachments"].reverse()
        self.assertEqual(json.dumps(audit(source)), json.dumps(initial))

    def test_rejects_partial_export_and_wrong_mode_shape(self):
        for fields in (
            {"schema_version": 2}, {"schema_version": True}, {"scope": "period_with_related_context"},
            {"selection": {}}, {"includes": None}, {"includes": {}}, {"includes": {"originals": 1}},
            {"includes": {"originals": "true"}}, {"includes": {"originals": False}},
            {"tables": {}}, {"tables": {"private_attachments": {}}}, {"attachments": None},
        ):
            with self.subTest(fields=fields), self.assertRaises(AuditError):
                audit({**export(), **fields})
        source = export(False)
        del source["attachments"]
        with self.assertRaises(AuditError):
            audit(source)

    def test_rejects_invalid_metadata_even_without_originals(self):
        for fields in (
            {"id": None}, {"id": " "}, {"id": "value "}, {"id": "value\x00"}, {"id": "\ud800"},
            {"byte_count": -1}, {"byte_count": True}, {"byte_count": "1"}, {"byte_count": 1.0}, {"byte_count": 0},
            {"sha256": None}, {"sha256": "z" * 64}, {"sha256": "a" * 63},
        ):
            source = export(False)
            source["tables"]["private_attachments"][0].update(fields)
            with self.subTest(fields=fields), self.assertRaises(AuditError):
                audit(source)

    def test_requires_one_original_per_metadata_row(self):
        source = export()
        source["tables"]["private_attachments"].append(source["tables"]["private_attachments"][0])
        with self.assertRaisesRegex(AuditError, "повторяется"):
            audit(source)
        source = export()
        source["attachments"].append(source["attachments"][0])
        with self.assertRaisesRegex(AuditError, "повторяется"):
            audit(source)
        source = export()
        source["attachments"] = source["attachments"][1:]
        with self.assertRaisesRegex(AuditError, "отсутствуют оригиналы"):
            audit(source)
        source["attachments"][0]["id"] = "unlisted"
        with self.assertRaisesRegex(AuditError, "без метаданных"):
            audit(source)

    def test_checks_base64_size_and_both_sha256_values(self):
        for encoded in (None, "", "YQ=\n", "Y?==", "YR==", "YQ====", "яQ=="):
            source = export()
            source["attachments"][0]["base64"] = encoded
            with self.subTest(encoded=encoded), self.assertRaises(AuditError):
                audit(source)
        source = export()
        del source["attachments"][0]["base64"]
        source["attachments"][0]["archive_path"] = PRIVATE
        with self.assertRaisesRegex(AuditError, "строку base64"):
            audit(source)
        source = export()
        source["attachments"][0]["sha256"] = "f" * 64
        with self.assertRaisesRegex(AuditError, "расходится с метаданными"):
            audit(source)
        source = export()
        source["attachments"][0]["base64"] = "Yg=="  # Different byte, same length.
        with self.assertRaisesRegex(AuditError, "Содержимое оригинала"):
            audit(source)
        source = export()
        source["tables"]["private_attachments"][0]["byte_count"] = 2  # Same encoded length for 1 and 2 bytes.
        with self.assertRaisesRegex(AuditError, "Размер оригинала"):
            audit(source)

    def test_cli_has_only_aggregate_stdout_and_keeps_files_unchanged(self):
        scripts = Path(__file__).parent
        with TemporaryDirectory() as directory:
            work = Path(directory)
            script = work / "audit_attachments.py"
            copyfile(scripts / script.name, script)
            copyfile(scripts / "audit_prime_meals.py", work / "audit_prime_meals.py")
            path = work / f"{PRIVATE}.json"
            source = export()
            original = json.dumps(source)
            path.write_text(original, encoding="utf-8")
            before = set(work.iterdir())
            command = [sys.executable, script, path]
            first, second = [subprocess.run(command, capture_output=True, text=True, timeout=5) for _ in range(2)]
            self.assertEqual((first.returncode, second.returncode), (0, 0), first.stderr)
            self.assertEqual(first.stdout, second.stdout)
            self.assertEqual(json.loads(first.stdout), audit(source))
            secret = (PRIVATE, source["attachments"][0]["sha256"], source["attachments"][0]["base64"])
            for value in secret:
                self.assertNotIn(value, first.stdout + first.stderr)
            self.assertEqual(path.read_text(encoding="utf-8"), original)
            self.assertEqual(set(work.iterdir()), before)

            source["attachments"][0]["base64"] = PRIVATE
            path.write_text(json.dumps(source), encoding="utf-8")
            failure = subprocess.run(command, capture_output=True, text=True, timeout=5)
            self.assertEqual((failure.returncode, failure.stdout), (1, ""))
            self.assertTrue(failure.stderr)
            for value in secret:
                self.assertNotIn(value, failure.stderr)
