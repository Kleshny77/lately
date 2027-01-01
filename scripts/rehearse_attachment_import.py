#!/usr/bin/env python3
"""Rehearse storing exported originals and their meal links in disposable SQLite."""

import argparse
from contextlib import closing
from dataclasses import dataclass
from functools import partial
from hashlib import sha256
import json
from pathlib import Path
import sqlite3
import sys
from tempfile import TemporaryDirectory
from time import perf_counter

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_attachments import attachment_id, audit, digest, inspect_export_file, metadata_by_id, verified_original_bytes
from audit_prime_meals import AuditError, export_tables, row_id, table_rows


MAX_ORIGINAL_BYTES = 8 * 1024 * 1024
MAX_BATCH_BYTES = 128 * 1024 * 1024
TARGET_TABLES = {
    "record": "records",
    "product": "nutrition_products",
    "purchase": "nutrition_purchases",
    "batch": "nutrition_batches",
    "consumption": "nutrition_consumptions",
}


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
    target_kind: str = "record"

    @property
    def target_id(self):
        return self.meal_source_id

    def target_key(self, *, mixed_targets=False):
        if mixed_targets:
            return json.dumps([self.target_kind, self.target_id], separators=(",", ":"))
        if self.target_kind != "record":
            raise AuditError("Вложение должно быть явно связано с записью питания.")
        return self.target_id

    def values(self, *, mixed_targets=False):
        return self.source_id, self.target_key(mixed_targets=mixed_targets), self.name, self.mime_type, self.digest, self.size, self.data


def storage_text(value, field):
    if not isinstance(value, str):
        raise AuditError(f"Поле {field} должно содержать строку.")
    try:
        value.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError(f"Поле {field} должно содержать корректный текст.") from None
    return value


def attachment_for_rehearsal(export, original_reader=verified_original_bytes):
    tables = export_tables(export)
    metadata = table_rows(tables, "private_attachments")
    if len(metadata) != 1:
        raise AuditError("Для репетиции нужна одна строка метаданных вложения.")
    content = None

    def read_original(row, size, expected_digest):
        nonlocal content
        content = original_reader(row, size, expected_digest)
        return len(content)

    coverage = audit(export, read_original)
    if coverage["verified_original_count"] != 1:
        raise AuditError("Для репетиции нужен один проверенный оригинал.")
    return verified_attachment(tables, metadata[0], export["attachments"][0], content)


def index_record_targets(tables, table="records"):
    targets = {}
    for record in table_rows(tables, table):
        if isinstance(record, dict) and isinstance(record.get("id"), str):
            targets.setdefault(record["id"], []).append(record)
    return targets


def target_kind_for_rehearsal(value, mixed_targets):
    if not mixed_targets:
        if value != "record":
            raise AuditError("Вложение должно быть явно связано с записью питания.")
    elif not isinstance(value, str) or value not in TARGET_TABLES:
        raise AuditError("Некорректный тип связи вложения.")
    return value


def target_id_for_rehearsal(row, table, field):
    target = storage_text(row_id(row, table, field), field)
    if "\x00" in target:
        raise AuditError(f"Некорректное поле {field}.")
    return target


def confirm_active_meal(targets, target):
    records = targets.get(target, [])
    if len(records) != 1 or records[0].get("kind") != "meal":
        raise AuditError("Вложение должно ссылаться на одну сохранённую запись питания.")
    active = records[0].get("active")
    if type(active) is not int or active != 1:
        raise AuditError("Связанная запись питания должна быть активной.")


def verified_attachment(tables, row, original, content, targets=None, *, mixed_targets=False):
    kind = target_kind_for_rehearsal(row.get("target_kind"), mixed_targets)
    target = target_id_for_rehearsal(row, "private_attachments", "target_id")
    if targets is None:
        targets = {"record": index_record_targets(tables)}
    if kind == "record":
        confirm_active_meal(targets["record"], target)
    else:
        matches = targets[kind].get(target, [])
        if len(matches) != 1:
            raise AuditError("Вложение должно ссылаться на один сохранённый объект питания.")
        if kind == "consumption":
            record_id = target_id_for_rehearsal(matches[0], TARGET_TABLES[kind], "record_id")
            confirm_active_meal(targets["record"], record_id)

    name = storage_text(row.get("name"), "name")
    mime_type = storage_text(row.get("mime_type"), "mime_type")
    for field, value in (("name", name), ("mime_type", mime_type)):
        if original.get(field) != value:
            raise AuditError(f"Поле {field} оригинала расходится с метаданными.")
    return Attachment(row["id"], target, name, mime_type, digest(row), row["byte_count"], content, kind)


def archived_original_reader(original_verifier):
    def read_original(row, size, expected_digest):
        if size > MAX_ORIGINAL_BYTES:
            raise AuditError("Размер оригинала превышает 8 МиБ.")
        content = bytearray()
        original_verifier(row, size, expected_digest, collect=content.extend)
        return bytes(content)

    return read_original


def archived_attachment_for_rehearsal(export, original_verifier):
    return attachment_for_rehearsal(export, archived_original_reader(original_verifier))


def attachment_from_file(path):
    return inspect_export_file(path, attachment_for_rehearsal, archived_attachment_for_rehearsal)


def check_batch_sizes(sizes):
    if any(size > MAX_ORIGINAL_BYTES for size in sizes):
        raise AuditError("Размер оригинала превышает 8 МиБ.")
    if sum(sizes) > MAX_BATCH_BYTES:
        raise AuditError("Общий размер оригиналов превышает 128 МиБ.")


def attachments_for_rehearsal(export, original_reader=verified_original_bytes, *, mixed_targets=False):
    tables = export_tables(export)
    metadata = table_rows(tables, "private_attachments")
    declared = metadata_by_id(metadata)
    if not declared:
        raise AuditError("Для репетиции нужна непустая партия оригиналов.")
    check_batch_sizes([size for size, _ in declared.values()])

    content = {}
    def read_original(row, size, expected_digest):
        data = original_reader(row, size, expected_digest)
        content[attachment_id(row)] = data
        return len(data)

    coverage = audit(export, read_original)
    if coverage["verified_original_count"] != len(declared):
        raise AuditError("Для репетиции нужны все проверенные оригиналы партии.")
    originals = {attachment_id(row): row for row in export["attachments"]}
    kinds = {target_kind_for_rehearsal(row.get("target_kind"), mixed_targets) for row in metadata}
    if "consumption" in kinds:
        kinds.add("record")
    targets = {kind: index_record_targets(tables, TARGET_TABLES[kind]) for kind in sorted(kinds)}
    return [verified_attachment(tables, row, originals[row["id"]], content[row["id"]], targets,
                                mixed_targets=mixed_targets) for row in metadata]


def archived_attachments_for_rehearsal(export, original_verifier, *, mixed_targets=False):
    return attachments_for_rehearsal(export, archived_original_reader(original_verifier), mixed_targets=mixed_targets)


def attachments_from_file(path, *, mixed_targets=False):
    return inspect_export_file(path, partial(attachments_for_rehearsal, mixed_targets=mixed_targets),
                               partial(archived_attachments_for_rehearsal, mixed_targets=mixed_targets))


def open_storage(path):
    connection = sqlite3.connect(path)
    try:
        connection.execute("PRAGMA foreign_keys = ON")
    except sqlite3.Error:
        connection.close()
        raise
    return connection


def save_original_in_transaction(connection, attachment, *, mixed_targets=False):
    values = attachment.values(mixed_targets=mixed_targets)
    connection.execute("""
        INSERT INTO stored_files (source_id, meal_source_id, name, mime_type, sha256, byte_count, content)
        VALUES (?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT (source_id) DO NOTHING
        """, values)
    saved = connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone()
    if saved is None or saved[1:] != values:
        raise AuditError("Исходный идентификатор уже связан с другими данными.")
    return saved[0]


def save_original(connection, attachment, *, mixed_targets=False):
    with connection:
        return save_original_in_transaction(connection, attachment, mixed_targets=mixed_targets)


def confirm_saved(connection, attachment, stored_id, *, mixed_targets=False):
    saved = connection.execute(READ_ORIGINAL, (attachment.source_id,)).fetchone()
    if saved != (stored_id, *attachment.values(mixed_targets=mixed_targets)):
        raise AuditError("После открытия хранилища вложение или его связь расходятся с источником.")
    content = saved[-1]
    if len(content) != attachment.size or sha256(content).hexdigest() != attachment.digest:
        raise AuditError("После открытия хранилища размер или SHA-256 не совпадает.")


def confirm_single_link(connection):
    stored_files = connection.execute("SELECT count(*) FROM stored_files").fetchone()[0]
    stored_links = connection.execute("""
        SELECT count(*) FROM stored_files
        JOIN meal_targets ON meal_targets.source_id = stored_files.meal_source_id
        """).fetchone()[0]
    if (stored_files, stored_links) != (1, 1):
        raise AuditError("В хранилище ожидаются один файл и одна связь с записью питания.")
    return stored_files, stored_links


def verify_replay(connection, attachment, stored_id):
    # Check the restored copy as read before replay can change it.
    confirm_saved(connection, attachment, stored_id)
    confirm_single_link(connection)
    if save_original(connection, attachment) != stored_id:
        raise AuditError("Повторное сохранение изменило идентификатор файла.")
    confirm_saved(connection, attachment, stored_id)
    return confirm_single_link(connection)


def backup_database(source, destination):
    destination.touch(mode=0o600, exist_ok=False)
    with closing(open_storage(destination)) as copy:
        source.backup(copy)


def restore_and_verify(archive, restored, attachment, stored_id):
    started = perf_counter()
    with closing(sqlite3.connect(archive.resolve().as_uri() + "?mode=ro", uri=True)) as source:
        backup_database(source, restored)
    with closing(open_storage(restored)) as connection:
        verify_replay(connection, attachment, stored_id)
    return round((perf_counter() - started) * 1000, 3)


def rehearse(export, *, verify_backup_restore=False):
    return rehearse_original(attachment_for_rehearsal(export), verify_backup_restore=verify_backup_restore)


def rehearse_original(attachment, *, verify_backup_restore=False):
    restore_ms = None
    with TemporaryDirectory(prefix="attachment-rehearsal-") as work:
        database = Path(work) / "attachments.sqlite3"
        database.touch(mode=0o600, exist_ok=False)
        with closing(open_storage(database)) as connection:
            connection.executescript(CREATE_STORAGE)
            with connection:
                connection.execute("INSERT INTO meal_targets (source_id) VALUES (?)", (attachment.meal_source_id,))
            stored_id = save_original(connection, attachment)

        with closing(open_storage(database)) as connection:
            stored_files, stored_links = verify_replay(connection, attachment, stored_id)
            if verify_backup_restore:
                archive = Path(work) / "backup.sqlite3"
                backup_database(connection, archive)
        if verify_backup_restore:
            restore_ms = restore_and_verify(archive, Path(work) / "restored.sqlite3", attachment, stored_id)

    report = {
        "schema_version": 1, "scope": "all", "stored_files": stored_files, "stored_links": stored_links,
        "verified_bytes": attachment.size, "idempotent_replay": True, "verified_after_reopen": True,
    }
    if restore_ms is not None:
        report.update(verified_after_restore=True, restore_and_verify_ms=restore_ms)
    return report


def validate_batch(attachments, *, mixed_targets=False):
    if not attachments:
        raise AuditError("Для репетиции нужна непустая партия оригиналов.")
    declared = metadata_by_id([{"id": item.source_id, "byte_count": item.size, "sha256": item.digest}
                               for item in attachments])
    check_batch_sizes([size for size, _ in declared.values()])
    for item in attachments:
        target_kind_for_rehearsal(item.target_kind, mixed_targets)
        target = storage_text(item.target_id, "target_id")
        if not target or target.strip() != target or "\x00" in target:
            raise AuditError("Некорректное поле target_id.")
        storage_text(item.name, "name")
        storage_text(item.mime_type, "mime_type")
        if not isinstance(item.data, bytes) or len(item.data) != item.size or sha256(item.data).hexdigest() != item.digest:
            raise AuditError("Содержимое оригинала расходится с метаданными.")


def confirm_batch_targets(connection, attachments, *, mixed_targets=False):
    actual_targets = {row[0] for row in connection.execute("SELECT source_id FROM meal_targets")}
    if actual_targets != {item.target_key(mixed_targets=mixed_targets) for item in attachments}:
        raise AuditError("Связанные записи питания расходятся с источником.")


def confirm_batch_links(connection, attachments, *, mixed_targets=False):
    confirm_batch_targets(connection, attachments, mixed_targets=mixed_targets)
    stored_files = connection.execute("SELECT count(*) FROM stored_files").fetchone()[0]
    stored_links = connection.execute("""
        SELECT count(*) FROM stored_files
        JOIN meal_targets ON meal_targets.source_id = stored_files.meal_source_id
        """).fetchone()[0]
    if stored_files != len(attachments) or stored_links != len(attachments):
        raise AuditError("Количество файлов или связей с записями питания расходится с источником.")
    return stored_files, stored_links


def resume_batch(connection, attachments, *, mixed_targets=False):
    attachments = list(attachments)
    validate_batch(attachments, mixed_targets=mixed_targets)
    if connection.in_transaction:
        raise AuditError("Для продолжения партии нужна отдельная транзакция.")
    expected = {item.source_id: item for item in attachments}

    # Keep the preflight, inserts and checks under a single writer lock.
    connection.execute("BEGIN IMMEDIATE")
    try:
        confirm_batch_targets(connection, attachments, mixed_targets=mixed_targets)
        stored_ids = dict(connection.execute("SELECT source_id, id FROM stored_files"))
        if not stored_ids.keys() <= expected.keys():
            raise AuditError("Сохранённые идентификаторы вложений расходятся с источником.")
        for source_id, stored_id in stored_ids.items():
            confirm_saved(connection, expected[source_id], stored_id, mixed_targets=mixed_targets)
        for item in attachments:
            if item.source_id not in stored_ids:
                stored_ids[item.source_id] = save_original_in_transaction(connection, item, mixed_targets=mixed_targets)
        for item in attachments:
            confirm_saved(connection, item, stored_ids[item.source_id], mixed_targets=mixed_targets)
        confirm_batch_links(connection, attachments, mixed_targets=mixed_targets)
        connection.commit()
    except BaseException:
        connection.rollback()
        raise
    return stored_ids


def verify_batch_replay(connection, attachments, stored_ids, *, mixed_targets=False):
    # Compare every original before replaying even the first command.
    for item in attachments:
        confirm_saved(connection, item, stored_ids[item.source_id], mixed_targets=mixed_targets)
    confirm_batch_links(connection, attachments, mixed_targets=mixed_targets)
    for item in attachments:
        if save_original(connection, item, mixed_targets=mixed_targets) != stored_ids[item.source_id]:
            raise AuditError("Повторное сохранение изменило идентификатор файла.")
    for item in attachments:
        confirm_saved(connection, item, stored_ids[item.source_id], mixed_targets=mixed_targets)
    return confirm_batch_links(connection, attachments, mixed_targets=mixed_targets)


def restore_batch_and_verify(archive, restored, attachments, stored_ids, *, mixed_targets=False):
    started = perf_counter()
    with closing(sqlite3.connect(archive.resolve().as_uri() + "?mode=ro", uri=True)) as source:
        backup_database(source, restored)
    with closing(open_storage(restored)) as connection:
        verify_batch_replay(connection, attachments, stored_ids, mixed_targets=mixed_targets)
    return round((perf_counter() - started) * 1000, 3)


def rehearse_batch(attachments, *, verify_backup_restore=False, mixed_targets=False, interrupt_after=None):
    attachments = list(attachments)
    validate_batch(attachments, mixed_targets=mixed_targets)
    if interrupt_after is not None and (type(interrupt_after) is not int or not 1 <= interrupt_after <= len(attachments)):
        raise AuditError("Размер сохранённого префикса должен быть от 1 до числа вложений.")
    restore_ms = None
    with TemporaryDirectory(prefix="attachment-rehearsal-") as work:
        database = Path(work) / "attachments.sqlite3"
        database.touch(mode=0o600, exist_ok=False)
        with closing(open_storage(database)) as connection:
            connection.executescript(CREATE_STORAGE)
            with connection:
                connection.executemany("INSERT INTO meal_targets (source_id) VALUES (?)",
                                       [(target,) for target in dict.fromkeys(item.target_key(mixed_targets=mixed_targets) for item in attachments)])
            if interrupt_after is None:
                stored_ids = resume_batch(connection, attachments, mixed_targets=mixed_targets)
            else:
                prefix = attachments[:interrupt_after]
                prefix_ids = {item.source_id: save_original(connection, item, mixed_targets=mixed_targets) for item in prefix}

        with closing(open_storage(database)) as connection:
            if interrupt_after is not None:
                if dict(connection.execute("SELECT source_id, id FROM stored_files")) != prefix_ids:
                    raise AuditError("Сохранённый префикс вложений расходится с источником.")
                for item in prefix:
                    confirm_saved(connection, item, prefix_ids[item.source_id], mixed_targets=mixed_targets)
                stored_ids = resume_batch(connection, attachments, mixed_targets=mixed_targets)
                if any(stored_ids[source_id] != stored_id for source_id, stored_id in prefix_ids.items()):
                    raise AuditError("Продолжение партии изменило идентификатор сохранённого файла.")
            stored_files, stored_links = verify_batch_replay(connection, attachments, stored_ids, mixed_targets=mixed_targets)
            if verify_backup_restore:
                archive = Path(work) / "backup.sqlite3"
                backup_database(connection, archive)
        if verify_backup_restore:
            restore_ms = restore_batch_and_verify(archive, Path(work) / "restored.sqlite3", attachments, stored_ids, mixed_targets=mixed_targets)

    report = {
        "schema_version": 1, "scope": "all", "stored_files": stored_files, "stored_links": stored_links,
        "verified_bytes": sum(item.size for item in attachments), "idempotent_replay": True, "verified_after_reopen": True,
    }
    if interrupt_after is not None:
        report.update(interrupted_after=interrupt_after, resumed_new_files=len(attachments) - interrupt_after,
                      verified_after_resume=True)
    if restore_ms is not None:
        report.update(verified_after_restore=True, restore_and_verify_ms=restore_ms)
    return report


def main():
    parser = argparse.ArgumentParser(description="Проверить сохранение одного вложения во временной базе")
    parser.add_argument("path", type=Path, help="полный переносимый экспорт JSON или ZIP с оригиналом")
    parser.add_argument("--batch", action="store_true", help="проверить все оригиналы и их связи в выгрузке")
    parser.add_argument("--mixed-targets", action="store_true", help="проверить объекты питания разных типов в партии")
    parser.add_argument("--interrupt-after", type=int, help="продолжить после сохранения указанного числа оригиналов")
    parser.add_argument("--verify-backup-restore", action="store_true", help="восстановить и проверить резервную копию")
    options = parser.parse_args()
    if options.mixed_targets and not options.batch:
        parser.error("--mixed-targets требует --batch")
    if options.interrupt_after is not None and not options.batch:
        parser.error("--interrupt-after требует --batch")
    try:
        if options.batch:
            attachments = attachments_from_file(options.path, mixed_targets=options.mixed_targets)
            report = rehearse_batch(attachments, verify_backup_restore=options.verify_backup_restore,
                                    mixed_targets=options.mixed_targets, interrupt_after=options.interrupt_after)
        else:
            report = rehearse_original(attachment_from_file(options.path), verify_backup_restore=options.verify_backup_restore)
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
