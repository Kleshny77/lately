#!/usr/bin/env python3
"""Verify attachment metadata and included originals in a portable export."""

import argparse
from base64 import b64decode, b64encode
from functools import partial
from hashlib import sha256
from io import TextIOWrapper
import json
from lzma import LZMAError
from pathlib import Path
import re
import stat
from struct import error as StructError
import sys
from zipfile import BadZipFile, LargeZipFile, ZipFile
from zlib import error as ZlibError

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, read_export, table_rows


SHA256_HEX = re.compile(r"[0-9a-fA-F]{64}")
ZIP_MANIFEST = "prime.json"
ZIP_SIGNATURE = b"PK\x03\x04"
ARCHIVED_ORIGINAL = re.compile(r"attachments/([0-9a-f]{64})\.(?:jpg|png|webp|heic|pdf)")
ARCHIVED_TABLE = re.compile(r"tables/[a-z_]+\.csv")
READ_CHUNK_BYTES = 256 * 1024


def attachment_id(row):
    identifier = row.get("id") if isinstance(row, dict) else None
    if not isinstance(identifier, str) or not identifier or identifier.strip() != identifier or "\x00" in identifier:
        raise AuditError("Некорректный идентификатор вложения.")
    try:
        identifier.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("Некорректный идентификатор вложения.") from None
    return identifier


def digest(row):
    value = row.get("sha256")
    if not isinstance(value, str) or not SHA256_HEX.fullmatch(value):
        raise AuditError("Поле sha256 должно содержать 64 шестнадцатеричных символа.")
    return value.lower()


def metadata_by_id(rows):
    metadata = {}
    for row in rows:
        identifier = attachment_id(row)
        if identifier in metadata:
            raise AuditError("В метаданных повторяется идентификатор вложения.")
        size = row.get("byte_count")
        if type(size) is not int or size < 1:
            raise AuditError("Поле byte_count должно содержать целое положительное число.")
        metadata[identifier] = (size, digest(row))
    return metadata


def verified_original_bytes(row, expected_size, expected_digest):
    encoded = row.get("base64")
    if not isinstance(encoded, str):
        raise AuditError("Оригинал должен содержать строку base64.")
    if len(encoded) != 4 * ((expected_size + 2) // 3):
        raise AuditError("Длина Base64 расходится с размером из метаданных.")
    try:
        data = b64decode(encoded, validate=True)
    except ValueError:
        raise AuditError("Некорректный Base64 оригинала.") from None
    # validate=True accepts nonzero padding bits that the exporter never writes.
    if b64encode(data).decode("ascii") != encoded:
        raise AuditError("Некорректный Base64 оригинала.")
    if len(data) != expected_size:
        raise AuditError("Размер оригинала расходится с метаданными.")
    if sha256(data).hexdigest() != expected_digest:
        raise AuditError("Содержимое оригинала расходится с SHA-256 из метаданных.")
    return data


def verify_original(row, expected_size, expected_digest):
    return len(verified_original_bytes(row, expected_size, expected_digest))


def audit(export, original_verifier=verify_original):
    tables = export_tables(export)
    includes = export.get("includes")
    if not isinstance(includes, dict) or type(includes.get("originals")) is not bool:
        raise AuditError("Поле includes.originals должно содержать true или false.")
    includes_originals = includes["originals"]

    originals = export.get("attachments")
    if not isinstance(originals, list):
        raise AuditError("Выгрузка должна содержать массив attachments.")
    if not includes_originals and originals:
        raise AuditError("В режиме метаданных массив attachments должен быть пуст.")

    metadata = metadata_by_id(table_rows(tables, "private_attachments"))
    verified = set()
    verified_bytes = 0
    for row in originals:
        identifier = attachment_id(row)
        if identifier in verified:
            raise AuditError("В массиве attachments повторяется идентификатор вложения.")
        if identifier not in metadata:
            raise AuditError("В массиве attachments есть оригинал без метаданных.")
        expected_size, expected_digest = metadata[identifier]
        if digest(row) != expected_digest:
            raise AuditError("SHA-256 оригинала расходится с метаданными.")
        verified_bytes += original_verifier(row, expected_size, expected_digest)
        verified.add(identifier)
    if includes_originals and len(verified) != len(metadata):
        raise AuditError("Для части метаданных отсутствуют оригиналы.")

    return {
        "schema_version": 1,
        "scope": "all",
        "includes_originals": includes_originals,
        "metadata_count": len(metadata),
        "declared_bytes": sum(size for size, _ in metadata.values()),
        "verified_original_count": len(verified),
        "verified_bytes": verified_bytes,
    }


def archive_entries(archive):
    seen = set()
    manifest = None
    originals = {}
    for entry in archive.infolist():
        name = entry.orig_filename
        kind = stat.S_IFMT(entry.external_attr >> 16) if entry.create_system == 3 else 0
        if name != entry.filename or entry.is_dir() or entry.external_attr & 0x10 or kind not in (0, stat.S_IFREG):
            raise AuditError("В ZIP обнаружена недопустимая запись.")
        if name in seen:
            raise AuditError("В ZIP повторяется путь к файлу.")
        seen.add(name)
        if name == ZIP_MANIFEST:
            manifest = entry
        elif ARCHIVED_ORIGINAL.fullmatch(name):
            originals[name] = entry
        elif ARCHIVED_TABLE.fullmatch(name):
            # Check that the local header matches the directory entry; CSV data
            # is outside the attachment audit.
            with archive.open(entry):
                pass
        else:
            raise AuditError("В ZIP обнаружен недопустимый путь.")
    if manifest is None:
        raise AuditError("В ZIP отсутствует JSON-манифест.")
    return manifest, originals


def verify_archived_original(archive, originals, row, expected_size, expected_digest, *, collect=None):
    path = row.get("archive_path")
    match = ARCHIVED_ORIGINAL.fullmatch(path) if isinstance(path, str) else None
    if match is None or match[1] != sha256(row["id"].encode("utf-8")).hexdigest() or "base64" in row:
        raise AuditError("Некорректная ссылка на оригинал в ZIP-манифесте.")
    entry = originals.pop(path, None)
    if entry is None:
        raise AuditError("Оригинал из ZIP-манифеста отсутствует в архиве или указан повторно.")
    if entry.file_size != expected_size:
        raise AuditError("Размер оригинала расходится с метаданными.")
    size = 0
    content_digest = sha256()
    with archive.open(entry) as source:
        while chunk := source.read(READ_CHUNK_BYTES):
            size += len(chunk)
            if size > expected_size:
                raise AuditError("Размер оригинала расходится с метаданными.")
            content_digest.update(chunk)
            if collect is not None:
                collect(chunk)
    if size != expected_size:
        raise AuditError("Размер оригинала расходится с метаданными.")
    if content_digest.hexdigest() != expected_digest:
        raise AuditError("Содержимое оригинала расходится с SHA-256 из метаданных.")
    return size


def inspect_zip(stream, inspect):
    try:
        with ZipFile(stream) as archive:
            manifest, originals = archive_entries(archive)
            with TextIOWrapper(archive.open(manifest), encoding="utf-8") as source:
                export = read_export(source)
            result = inspect(export, partial(verify_archived_original, archive, originals))
            if originals:
                raise AuditError("В ZIP есть оригиналы без ссылок из манифеста.")
            return result
    except (BadZipFile, LargeZipFile, OSError, EOFError, RuntimeError, ValueError, ZlibError, LZMAError, StructError):
        raise AuditError("Не удалось прочитать или проверить ZIP-архив.") from None


def audit_zip(stream):
    return inspect_zip(stream, audit)


def inspect_export_file(path, inspect_json, inspect_archive):
    try:
        with path.open("rb") as stream:
            signature = stream.read(len(ZIP_SIGNATURE))
            stream.seek(0)
            if path.suffix.lower() == ".zip" or signature == ZIP_SIGNATURE:
                return inspect_zip(stream, inspect_archive)
            with TextIOWrapper(stream, encoding="utf-8") as source:
                return inspect_json(read_export(source))
    except OSError:
        raise AuditError("Не удалось прочитать файл выгрузки.") from None


def audit_file(path):
    return inspect_export_file(path, audit, audit)


def main():
    parser = argparse.ArgumentParser(description="Проверить вложения в полном экспорте JSON или ZIP")
    parser.add_argument("path", type=Path, help="файл переносимой выгрузки")
    options = parser.parse_args()
    try:
        report = audit_file(options.path)
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
