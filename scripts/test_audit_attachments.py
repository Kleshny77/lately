"""Validate attachment coverage, integrity, and aggregate-only output."""

from base64 import b64encode
from hashlib import sha256
from io import BytesIO
import json
from pathlib import Path
from shutil import copyfile
import stat
from struct import unpack_from
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
import warnings
from zipfile import ZIP_DEFLATED, ZIP_STORED, ZipFile, ZipInfo

from audit_attachments import READ_CHUNK_BYTES, ZIP_MANIFEST, audit, audit_file, audit_zip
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


def archive_contents(mode=True, payloads=(b"a", b"hello")):
    manifest = export(mode, payloads)
    members = []
    for row, data in zip(manifest["attachments"], payloads):
        row.pop("base64")
        row["archive_path"] = "attachments/" + sha256(row["id"].encode()).hexdigest() + ".png"
        members.append((row["archive_path"], data))
    return manifest, members


def archive_bytes(manifest, members, compression=ZIP_DEFLATED):
    stream = BytesIO()
    with ZipFile(stream, "w", compression=compression) as writer:
        if manifest is not None:
            writer.writestr(ZIP_MANIFEST, json.dumps(manifest))
        with warnings.catch_warnings():
            warnings.simplefilter("ignore", UserWarning)
            for name, data in members:
                writer.writestr(name, data)
    return stream.getvalue()


def flipped_member(archive_data, name):
    with ZipFile(BytesIO(archive_data)) as archive:
        offset = archive.getinfo(name).header_offset
    filename_size, extra_size = unpack_from("<HH", archive_data, offset + 26)
    data_start = offset + 30 + filename_size + extra_size
    modified = bytearray(archive_data)
    modified[data_start] ^= 1
    return BytesIO(modified)


class ZipAttachmentAuditTests(unittest.TestCase):
    def test_same_report_for_zip_and_json_with_empty_and_large_original(self):
        for mode in (True, False):
            for payloads in ((), (b"x" * (READ_CHUNK_BYTES + 1), b"hello")):
                with self.subTest(mode=mode, files=len(payloads)):
                    manifest, members = archive_contents(mode, payloads)
                    members.append(("tables/private_attachments.csv", PRIVATE.encode()))
                    packed = archive_bytes(manifest, members)
                    expected = audit(export(mode, payloads))
                    self.assertEqual(json.dumps(audit_zip(BytesIO(packed))), json.dumps(expected))

    def test_archive_requires_one_unique_member_and_one_safe_matching_path_per_original(self):
        manifest, members = archive_contents()
        valid_path = members[0][0]
        extra = "attachments/" + "b" * 64 + ".jpg"
        for invalid_members in (
            members[1:], members + [members[0]], members + [(extra, b"x")],
            members + [(ZIP_MANIFEST, b"{}")], members + [("../" + PRIVATE, b"x")],
            members + [("/absolute", b"x")], members + [("tables\\rows.csv", b"x")],
        ):
            with self.subTest(members=invalid_members), self.assertRaises(AuditError):
                audit_zip(BytesIO(archive_bytes(manifest, invalid_members)))
        for path in (None, "../" + valid_path, members[1][0], valid_path + ".jpg", valid_path.upper()):
            document, matching_members = archive_contents()
            document["attachments"][0]["archive_path"] = path
            with self.subTest(path=path), self.assertRaisesRegex(AuditError, "Некорректная ссылка"):
                audit_zip(BytesIO(archive_bytes(document, matching_members)))
        document, matching_members = archive_contents()
        document["attachments"][0]["base64"] = "YQ=="
        with self.assertRaisesRegex(AuditError, "Некорректная ссылка"):
            audit_zip(BytesIO(archive_bytes(document, matching_members)))

    def test_missing_manifest_partial_scope_and_extra_file_in_metadata_mode(self):
        manifest, members = archive_contents()
        for document, entries in (
            (None, members), ({**manifest, "scope": "period_with_related_context"}, members),
            (export(False), members),
        ):
            with self.subTest(document=document), self.assertRaises(AuditError):
                audit_zip(BytesIO(archive_bytes(document, entries)))

    def test_rejects_entry_type_truncated_names_and_mismatched_local_headers(self):
        manifest, members = archive_contents()
        link = ZipInfo("tables/notes.csv")
        link.create_system = 3
        link.external_attr = (stat.S_IFLNK | 0o777) << 16
        with self.assertRaises(AuditError):
            audit_zip(BytesIO(archive_bytes(manifest, members + [(link, b"anything")])))
        padded = archive_bytes(manifest, members + [("tables/notes.csv_", b"notes")])
        with self.assertRaisesRegex(AuditError, "недопустимая запись"):
            audit_zip(BytesIO(padded.replace(b"tables/notes.csv_", b"tables/notes.csv\x00")))
        normal = archive_bytes(manifest, members + [("tables/notes.csv", b"notes")])
        with self.assertRaises(AuditError):
            audit_zip(BytesIO(normal.replace(b"tables/notes.csv", b"tables/../ab.csv", 1)))

    def test_crc_size_and_sha256_checked_for_originals_but_csv_payload_is_ignored(self):
        manifest, members = archive_contents()
        original_path = members[0][0]
        csv = "tables/notes.csv"
        packed = archive_bytes(manifest, members + [(csv, b"notes")], ZIP_STORED)
        with self.assertRaises(AuditError):
            audit_zip(flipped_member(packed, original_path))
        with self.assertRaises(AuditError):
            audit_zip(flipped_member(packed, ZIP_MANIFEST))
        self.assertEqual(audit_zip(flipped_member(packed, csv)), audit(export()))

        for data, message in ((b"longer", "Размер оригинала"), (b"b", "Содержимое оригинала")):
            with self.subTest(data=data), self.assertRaisesRegex(AuditError, message):
                audit_zip(BytesIO(archive_bytes(manifest, [(original_path, data), members[1]])))

    def test_cli_detects_zip_by_bytes_uses_same_report_and_hides_corrupt_member_path(self):
        manifest, members = archive_contents()
        packed = archive_bytes(manifest, members + [(PRIVATE + ".csv", b"value")])
        script = Path(__file__).with_name("audit_attachments.py")
        with TemporaryDirectory() as directory:
            path = Path(directory) / f"{PRIVATE}.export"
            valid = archive_bytes(manifest, members)
            path.write_bytes(valid)
            self.assertEqual(audit_file(path), audit(export()))
            self.assertEqual(path.read_bytes(), valid)
            self.assertEqual(list(Path(directory).iterdir()), [path])
            path.write_bytes(packed)
            failed = subprocess.run([sys.executable, script, path], capture_output=True, text=True, timeout=5)
            self.assertEqual((failed.returncode, failed.stdout), (1, ""))
            self.assertNotIn(PRIVATE, failed.stderr)
            self.assertNotIn(members[0][0], failed.stderr)
