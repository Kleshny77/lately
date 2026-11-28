#!/usr/bin/env python3
"""Audit the captured result of a mixed meal return on a test copy."""

import argparse
from datetime import datetime
from decimal import Decimal
from hashlib import sha256
import json
from pathlib import Path
import sys
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from plan_meal_return import same_json, snapshot
from plan_meal_return_mixed import plan
from plan_portion_return import stored_protein, verify_destination
from rehearse_meal_return_mixed import RehearsalError, prepare_requests


PROTECTED_FIELDS = {"id", "source", "kind", "consumption_id", "created_at"}
HISTORY_FIELDS = {"id", "before", "after", "reason", "created_at"}


def timestamp(value):
    if type(value) not in (Decimal, float, int):
        raise AuditError("В сохранённом ответе отсутствует корректное время.")
    number = Decimal(str(value))
    if not number.is_finite() or number < 0:
        raise AuditError("В сохранённом ответе отсутствует корректное время.")
    return number


def verify_receipts(commands, receipts):
    try:
        prepared = prepare_requests(commands)
    except RehearsalError as error:
        raise AuditError("Команды не образуют отдельные операции назначения.") from error
    if not isinstance(receipts, list) or len(receipts) != len(prepared):
        raise AuditError("Нужны три подтверждения в порядке команд.")
    by_operation = {}
    for command, receipt, (_, _, _, identifier) in zip(commands, receipts, prepared):
        if (not isinstance(receipt, dict) or receipt.keys() != {"id", "created"}
                or receipt["id"] != identifier or type(receipt["created"]) is not bool):
            raise AuditError("Подтверждение не соответствует ожидаемой команде.")
        by_operation[command["operation"]] = (command["body"], identifier)
    return by_operation


def record_state(record):
    raw = record.get("raw")
    active = record.get("active")
    if (not isinstance(raw, list) or len(raw) != 11 or any(not isinstance(cell, str) for cell in raw)
            or type(active) is not bool):
        raise AuditError("Нужны исходные поля записи назначения и состояние видимости.")
    try:
        encoded = json.dumps([raw, active], ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("В записи назначения нужен корректный текст UTF-8.") from None
    if record.get("revision") != sha256(encoded).hexdigest():
        raise AuditError("Ревизия записи назначения расходится с сохранённым содержимым.")
    return {"raw": raw, "active": active}


def verify_existing(before, after, *, active, portion=None, protein_mg=None):
    if (not isinstance(after, dict) or not PROTECTED_FIELDS <= before.keys()
            or not PROTECTED_FIELDS <= after.keys()
            or any(not same_json(before[key], after[key]) for key in PROTECTED_FIELDS)):
        raise AuditError("Изменились защищённые поля записи назначения.")
    timestamp(before["created_at"])
    old_state, new_state = record_state(before), record_state(after)
    if new_state["active"] is not active:
        raise AuditError("Видимость записи назначения расходится с ожидаемой.")
    old_raw, new_raw = old_state["raw"], new_state["raw"]
    if active:
        expected_protein = None if protein_mg is None else Decimal(f"{protein_mg}e-3")
        if new_raw[4] != portion or stored_protein(new_raw[6]) != expected_protein:
            raise AuditError("Порция или белок назначения расходятся с подтверждённой правкой.")
        if any(old_raw[index] != new_raw[index] for index in range(len(old_raw)) if index not in (4, 6)):
            raise AuditError("При правке изменились поля за пределами порции и белка.")
    elif not same_json(old_raw, new_raw):
        raise AuditError("При скрытии изменились поля записи.")
    return old_state, new_state


def verify_created(record, identifier, source):
    if not isinstance(record, dict):
        raise AuditError("Нужен сохранённый ответ о созданной записи.")
    verify_destination(record, identifier, record.get("revision"), source, source["protein_mg"])
    created_at = timestamp(record.get("created_at"))
    try:
        local_time = datetime.fromtimestamp(float(created_at), ZoneInfo("Europe/Moscow"))
    except (ValueError, OverflowError, OSError, ZoneInfoNotFoundError):
        raise AuditError("Не удалось сверить время создания записи назначения.") from None
    raw = record["raw"]
    expected_time, expected_note = "", ""
    if raw[0] == local_time.date().isoformat():
        expected_time = local_time.strftime("%H:%M")
        expected_note = "Время приблизительное: момент записи."
    if raw[2] != "" or raw[9] != "" or raw[1] != expected_time or raw[10] != expected_note:
        raise AuditError("Дополнительные поля созданной записи расходятся с ожидаемыми.")


def is_history_state(state):
    return (isinstance(state, dict) and type(state.get("active")) is bool
            and isinstance(state.get("raw"), list) and all(isinstance(cell, str) for cell in state["raw"]))


def history_items(response):
    if (not isinstance(response, dict) or response.keys() != {"items"}
            or not isinstance(response["items"], list)):
        raise AuditError("Нужен полный ответ истории записи назначения.")
    items = {}
    previous = None
    for item in response["items"]:
        if (not isinstance(item, dict) or item.keys() != HISTORY_FIELDS
                or not isinstance(item["id"], str) or not item["id"] or item["id"] in items
                or not is_history_state(item["before"]) or not is_history_state(item["after"])
                or not isinstance(item["reason"], str)):
            raise AuditError("В истории отсутствуют поля или повторяется идентификатор ревизии.")
        order = (timestamp(item["created_at"]), item["id"])
        if previous is not None and order < previous:
            raise AuditError("Ревизии должны идти в порядке времени и идентификатора.")
        items[item["id"]] = item
        previous = order
    return items


def verify_history(before, after, receipt_id, reason, old_state, new_state):
    previous, current = history_items(before), history_items(after)
    if receipt_id in previous or current.keys() != previous.keys() | {receipt_id}:
        raise AuditError("В истории должна появиться ровно одна подтверждённая ревизия.")
    if any(not same_json(row, current[key]) for key, row in previous.items()):
        raise AuditError("Ранее сохранённая ревизия изменилась.")
    added = current[receipt_id]
    if previous and timestamp(added["created_at"]) < timestamp(next(reversed(previous.values()))["created_at"]):
        raise AuditError("Время новой ревизии предшествует сохранённой истории.")
    if (added["reason"] != reason or not same_json(added["before"], old_state)
            or not same_json(added["after"], new_state)):
        raise AuditError("Новая ревизия расходится с командой или сохранёнными состояниями.")
    return current.keys()


def audit(evidence):
    if not isinstance(evidence, dict) or evidence.keys() != {
        "packet", "receipts", "records_after", "histories_before", "histories_after",
    }:
        raise AuditError("Нужен полный пакет исходных и сохранённых ответов.")
    packet = evidence["packet"]
    _, commands = plan(packet)
    operations = verify_receipts(commands, evidence["receipts"])
    _, created_target = operations["create_meal"]
    correction, _ = operations["correct_portion"]
    deletion, _ = operations["hide_meal"]
    old_targets = {correction["record_id"], deletion["record_id"]}
    records, histories_before, histories_after = (
        evidence["records_after"], evidence["histories_before"], evidence["histories_after"],
    )
    for value, expected in ((records, old_targets | {created_target}), (histories_before, old_targets),
                            (histories_after, old_targets)):
        if not isinstance(value, dict) or value.keys() != expected:
            raise AuditError("Ответы записей и истории должны покрывать все ожидаемые ID назначения.")

    _, source_after = snapshot(packet["after"])
    created_source = source_after[next(iter(packet["creations"]))]
    verify_created(records[created_target], created_target, created_source)

    seen_revisions = set()
    corrected_source = source_after[packet["correction"]["checkpoint"]["source_meal_id"]]
    for step, operation in (("correction", "correct_portion"), ("deletion", "hide_meal")):
        command, receipt_id = operations[operation]
        target = command["record_id"]
        previous = packet[step]["destination"]
        if step == "correction":
            old_state, new_state = verify_existing(
                previous, records[target], active=True, portion=command["fields"]["portion"],
                protein_mg=corrected_source["protein_mg"],
            )
        else:
            old_state, new_state = verify_existing(previous, records[target], active=False)
        identifiers = verify_history(histories_before[target], histories_after[target], receipt_id,
                                     command["reason"], old_state, new_state)
        if seen_revisions.intersection(identifiers):
            raise AuditError("Идентификатор ревизии повторяется в истории разных записей.")
        seen_revisions.update(identifiers)
    return {
        "schema_version": 1, "verified_receipts": 3, "verified_records": 3,
        "created_meals": 1, "corrected_meals": 1, "hidden_meals": 1, "added_revisions": 2,
    }


def main():
    parser = argparse.ArgumentParser(description="Сверить результат возврата по смешанному журналу")
    parser.add_argument("path", type=Path, help="JSON-файл с планом и сохранёнными ответами тестовой копии")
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
