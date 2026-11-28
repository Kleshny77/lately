#!/usr/bin/env python3
"""Plan returning a single measured portion correction from saved API data."""

import argparse
from decimal import Decimal, DecimalException
from hashlib import sha256
import json
from pathlib import Path
import re
import sys
from uuid import UUID, uuid5

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from plan_meal_return import (
    MAX_CURSOR, MEAL_UUID, SIMPLE_MEAL_FIELDS, protein_from_density, same_json, snapshot,
    validate_date, validate_grams, validate_recorded_at,
)
from plan_prime_meals import api_name, whole_grams


DESTINATION_REVISION = re.compile(r"[0-9a-f]{64}")
STORED_DECIMAL = re.compile(r"[+-]?[0-9]+(?:[.,][0-9]+)?(?:[eE][+-]?[0-9]+)?")
# UUIDv5 of urn:lately:portion-return:v1 in the standard URL namespace.
RETURN_NAMESPACE = UUID("a779aeda-6839-5ca9-b93e-d5ab34a27c22")
REASON = "Возврат подтверждённой правки порции"


def read_checkpoint(value):
    if not isinstance(value, dict):
        raise AuditError("Нужна контрольная точка привязки исходной записи к назначению.")
    source_id = value.get("source_meal_id")
    if not isinstance(source_id, str) or MEAL_UUID.fullmatch(source_id) is None:
        raise AuditError("Нужен канонический UUID исходной записи.")
    record_id = value.get("destination_record_id")
    if (not isinstance(record_id, str) or not 1 <= len(record_id) <= 200
            or record_id.strip() != record_id or "\x00" in record_id
            or any("\ud800" <= char <= "\udfff" for char in record_id)):
        raise AuditError("Некорректный идентификатор записи назначения.")
    revision = value.get("destination_revision")
    if not isinstance(revision, str) or DESTINATION_REVISION.fullmatch(revision) is None:
        raise AuditError("Нужна зафиксированная ревизия записи назначения.")
    return source_id, record_id, revision


def verify_simple_meal(previous):
    if previous.keys() != SIMPLE_MEAL_FIELDS:
        raise AuditError("Исходный снимок должен содержать простую запись с измеренной порцией.")
    name = api_name(previous["name"])
    if name is None or name != previous["name"] or name.strip() != name:
        raise AuditError("Название записи должно сохраняться при возврате дословно.")
    validate_date(previous["date"])
    validate_recorded_at(previous["recorded_at"])
    validate_grams(previous["grams"])
    revision = previous["revision"]
    if type(revision) is not int or not 1 <= revision < MAX_CURSOR:
        raise AuditError("Некорректная исходная ревизия записи питания.")
    protein = protein_from_density(previous["grams"], previous["protein_mg_per_100g"])
    if not same_json(previous["protein_mg"], protein):
        raise AuditError("Белок исходной порции расходится с расчётом.")
    return protein


def verify_correction(previous, corrected, command):
    if not isinstance(command, dict) or command.keys() != {"grams", "revision"}:
        raise AuditError("Нужна исходная команда правки массы без дополнительных полей.")
    before_protein = verify_simple_meal(previous)
    revision = previous["revision"]
    grams = command["grams"]
    validate_grams(grams)
    if type(command["revision"]) is not int or command["revision"] != revision or grams == previous["grams"]:
        raise AuditError("Команда должна менять массу с актуальной исходной ревизии.")
    after_protein = protein_from_density(grams, previous["protein_mg_per_100g"])
    expected = {**previous, "grams": grams, "revision": revision + 1, "protein_mg": after_protein}
    if not same_json(corrected, expected):
        raise AuditError("Снимки расходятся с ожидаемой правкой массы, белка или ревизии.")
    return before_protein, after_protein


def stored_protein(raw):
    if raw == "":
        return None
    if not isinstance(raw, str) or STORED_DECIMAL.fullmatch(raw.strip()) is None:
        raise AuditError("Белок в записи назначения должен быть десятичным числом или пустым полем.")
    try:
        return Decimal(raw.strip().replace(",", "."))
    except DecimalException:
        raise AuditError("Белок в записи назначения выходит за пределы поддерживаемого формата.") from None


def verify_destination(destination, record_id, revision, previous, protein_mg):
    if (not isinstance(destination, dict) or destination.get("id") != record_id or destination.get("kind") != "meal"
            or destination.get("source") != "native" or destination.get("active") is not True
            or "consumption_id" not in destination or destination["consumption_id"] is not None):
        raise AuditError("Нужна активная запись питания назначения с указанным ID и без связанного потребления.")
    if destination.get("revision") != revision:
        raise AuditError("Ревизия записи назначения изменилась после контрольной точки.")
    raw = destination.get("raw")
    if not isinstance(raw, list) or len(raw) != 11 or any(not isinstance(value, str) for value in raw):
        raise AuditError("В записи назначения нужен исходный массив из 11 текстовых полей.")
    try:
        encoded = json.dumps([raw, True], ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("В записи назначения нужен корректный текст UTF-8.") from None
    if sha256(encoded).hexdigest() != revision:
        raise AuditError("Содержимое записи назначения расходится с её ревизией.")
    if raw[0] != previous["date"] or raw[3] != previous["name"] or whole_grams(raw[4]) != previous["grams"]:
        raise AuditError("Дата, название или масса записи назначения расходятся с исходным снимком.")
    if any(raw[index] != "" for index in (5, 7, 8)):
        raise AuditError("В записи назначения есть дополнительные значения нутриентов.")
    expected_protein = None if protein_mg is None else Decimal(f"{protein_mg}e-3")
    if stored_protein(raw[6]) != expected_protein:
        raise AuditError("Белок записи назначения расходится с исходным снимком.")


def verify_correction_source(packet, source_id):
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if after_cursor != before_cursor + 1:
        raise AuditError("Между снимками должно быть ровно одно событие журнала.")
    if before.keys() != after.keys() or source_id not in before:
        raise AuditError("В обоих снимках нужен тот же набор записей и привязанная порция.")
    if any(not same_json(meal, after[identifier]) for identifier, meal in before.items() if identifier != source_id):
        raise AuditError("Между снимками изменилась другая запись питания.")
    if any(packet.get(field) != {"status": "not_requested"} for field in ("stock_before", "stock_after")):
        raise AuditError("Оба снимка должны подтверждать отсутствие складского списания.")

    previous, corrected = before[source_id], after[source_id]
    before_protein, after_protein = verify_correction(previous, corrected, packet.get("correction_request"))
    return previous, corrected, before_protein, after_protein, len(before) - 1


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, привязкой и командой правки.")
    source_id, record_id, revision = read_checkpoint(packet.get("checkpoint"))
    previous, corrected, before_protein, after_protein, unchanged = verify_correction_source(packet, source_id)
    verify_destination(packet.get("destination"), record_id, revision, previous, before_protein)
    new_grams = corrected["grams"]
    new_revision = corrected["revision"]
    return {
        "schema_version": 1, "cursor_advance": 1, "unchanged_meals": unchanged, "corrected_meals": 1,
        "before_grams": previous["grams"], "after_grams": new_grams,
        "before_protein_mg": before_protein, "after_protein_mg": after_protein,
    }, {
        "body": {
            "record_id": record_id, "revision": revision,
            "fields": {"portion": f"{new_grams} г", "protein_g": None if after_protein is None else after_protein / 1000},
            "reason": REASON,
        },
        "idempotency_key": str(uuid5(RETURN_NAMESPACE, f"{source_id}:{new_revision}")),
    }


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата одной правки порции")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, привязкой и командой правки")
    options = parser.parse_args()
    try:
        report, _ = plan(read_export_file(options.path))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
