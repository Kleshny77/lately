#!/usr/bin/env python3
"""Rehearse storing one exported original and its meal link in disposable SQLite."""

import argparse
from contextlib import closing
from dataclasses import dataclass
from hashlib import sha256
import json
from pathlib import Path
import sqlite3
import sys
from tempfile import TemporaryDirectory

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_attachments import audit, digest, verified_original_bytes
from audit_prime_meals import AuditError, export_tables, read_export_file, row_id, table_rows


CREATE_STORAGE = """
CREATE TABLE meal_targets (
    source_id TEXT NOT NULL PRIMARY KEY
);
CREATE TABLE stored_files (
    id INTEGER PRIMARY KEY,
    source_id TEXT NOT NULL UNIQUE,
    meal_source_id TEXT NOT NULL REFERENCES meal_targets(source_id),
    name TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    byte_count INTEGER NOT NULL CHECK (byte_count > 0),
    content BLOB NOT NULL CHECK (typeof(content) = 'blob' AND length(content) = byte_count)
);
"""
READ_ORIGINAL = """
SELECT id, source_id, meal_source_id, name, mime_type, sha256, byte_count, content
FROM stored_files WHERE source_id = ?
"""


@dataclass(frozen=True)
class Attachment:
    source_id: str
    meal_source_id: str
    name: str
    mime_type: str
    digest: str
    size: int
    data: bytes

    def values(self):
        return self.source_id, self.meal_source_id, self.name, self.mime_type, self.digest, self.size, self.data


def storage_text(value, field):
    if not isinstance(value, str):
        raise AuditError(f"Поле {field} должно содержать строку.")
    try:
        value.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError(f"Поле {field} должно содержать корректный текст.") from None
    return value


def attachment_for_rehearsal(export):
    tables = export_tables(export)
    metadata = table_rows(tables, "private_attachments")
    if len(metadata) != 1:
        raise AuditError("Для репетиции нужна одна строка метаданных вложения.")
    content = None

    def read_original(row, size, expected_digest):
        nonlocal content
        content = verified_original_bytes(row, size, expected_digest)
        return len(content)

    coverage = audit(export, read_original)
    if coverage["verified_original_count"] != 1:
        raise AuditError("Для репетиции нужен один проверенный оригинал.")
    row = metadata[0]
    if row.get("target_kind") != "record":
        raise AuditError("Вложение должно быть явно связано с записью питания.")
    target = storage_text(row_id(row, "private_attachments", "target_id"), "target_id")
    if "\x00" in target:
        raise AuditError("Некорректное поле target_id.")
    records = [record for record in table_rows(tables, "records")
               if isinstance(record, dict) and record.get("id") == target]
    if len(records) != 1 or records[0].get("kind") != "meal":
        raise AuditError("Вложение должно ссылаться на одну сохранённую запись питания.")
    active = records[0].get("active")
    if type(active) is not int or active != 1:
        raise AuditError("Связанная запись питания должна быть активной.")

    name = storage_text(row.get("name"), "name")
    mime_type = storage_text(row.get("mime_type"), "mime_type")
    original = export["attachments"][0]
    for field, value in (("name", name), ("mime_type", mime_type)):
        if original.get(field) != value:
            raise AuditError(f"Поле {field} оригинала расходится с метаданными.")
    return Attachment(row["id"], target, name, mime_type, digest(row), row["byte_count"], content)


def open_storage(path):
    connection = sqlite3.connect(path)
    try:
        connection.execute("PRAGMA foreign_keys = ON")
    except sqlite3.Error:
        connection.close()
        raise
    return connection


def save_original(connection, attachment):
    values = attachment.values()
    with connection:
        connection.execute("""
            INSERT INTO stored_files (source_id, meal_source_id, name, mime_type, sha256, byte_count, content)
            VALUES (?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT (source_id) DO NOTHING
            """, values)
        saved = connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone()
        if saved is None or saved[1:] != values:
            raise AuditError("Исходный идентификатор уже связан с другими данными.")
        return saved[0]


def confirm_saved(connection, attachment, stored_id):
    saved = connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone()
    if saved != (stored_id, *attachment.values()):
        raise AuditError("После открытия хранилища вложение или его связь расходятся с источником.")
    content = saved[-1]
    if len(content) != attachment.size or sha256(content).hexdigest() != attachment.digest:
        raise AuditError("После открытия хранилища размер или SHA-256 не совпадает.")


def rehearse(export):
    attachment = attachment_for_rehearsal(export)
    with TemporaryDirectory(prefix="attachment-rehearsal-") as work:
        database = Path(work) / "attachments.sqlite3"
        database.touch(mode=0o600, exist_ok=False)
        with closing(open_storage(database)) as connection:
            connection.executescript(CREATE_STORAGE)
            with connection:
                connection.execute("INSERT INTO meal_targets (source_id) VALUES (?)", (attachment.meal_source_id,))
            stored_id = save_original(connection, attachment)

        with closing(open_storage(database)) as connection:
            confirm_saved(connection, attachment, stored_id)
            if save_original(connection, attachment) != stored_id:
                raise AuditError("Повторное сохранение изменило идентификатор файла.")
            confirm_saved(connection, attachment, stored_id)
            stored_files = connection.execute("SELECT count(*) FROM stored_files").fetchone()[0]
            stored_links = connection.execute("""
                SELECT count(*) FROM stored_files
                JOIN meal_targets ON meal_targets.source_id = stored_files.meal_source_id
                """).fetchone()[0]
            if (stored_files, stored_links) != (1, 1):
                raise AuditError("После повтора ожидаются один файл и одна связь с записью питания.")

    return {
        "schema_version": 1, "scope": "all", "stored_files": stored_files, "stored_links": stored_links,
        "verified_bytes": attachment.size, "idempotent_replay": True, "verified_after_reopen": True,
    }


def main():
    parser = argparse.ArgumentParser(description="Проверить сохранение одного вложения во временной базе")
    parser.add_argument("path", type=Path, help="полный переносимый JSON-экспорт с оригиналом")
    options = parser.parse_args()
    try:
        report = rehearse(read_export_file(options.path))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    except (sqlite3.Error, OSError):
        print("Не удалось выполнить проверку во временном хранилище.", file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
