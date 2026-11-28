#!/usr/bin/env python3
"""Verify attachment metadata and included originals in a portable JSON export."""

import argparse
from base64 import b64decode, b64encode
from hashlib import sha256
import json
from pathlib import Path
import re
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, read_export_file, table_rows


SHA256_HEX = re.compile(r"[0-9a-fA-F]{64}")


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


def verify_original(row, expected_size, expected_digest):
    if digest(row) != expected_digest:
        raise AuditError("SHA-256 оригинала расходится с метаданными.")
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
    return len(data)


def audit(export):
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
        verified_bytes += verify_original(row, *metadata[identifier])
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


def main():
    parser = argparse.ArgumentParser(description="Проверить вложения в полном JSON-экспорте")
    parser.add_argument("path", type=Path, help="файл переносимой выгрузки")
    options = parser.parse_args()
    try:
        report = audit(read_export_file(options.path))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
