#!/usr/bin/env python3
"""Plan returning one simple meal from a pair of saved history snapshots."""

import argparse
from datetime import date, datetime
import json
from pathlib import Path
import re
import sys
from uuid import UUID, uuid5

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from plan_prime_meals import MAX_GRAMS, MAX_PROTEIN_DENSITY, api_name
from plan_stock_lot import parse_timestamp


MAX_CURSOR = 2**63 - 1
CURSOR = re.compile(r"0|[1-9][0-9]{0,18}")
MEAL_UUID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")
RECORDED_AT = re.compile(r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.[0-9]{1,9})?Z")
CREATE_FIELDS = {"name", "date", "grams"}
SIMPLE_MEAL_FIELDS = CREATE_FIELDS | {"id", "recorded_at", "revision", "protein_mg_per_100g", "protein_mg"}
ARCHIVE_RECIPIENT = "archive"
LATELY_RECIPIENT = "lately"
# UUIDv5 of urn:lately:meal-return:v1 in the standard URL namespace.
RETURN_NAMESPACE = UUID("fea72c11-d78a-5694-bd5e-908a46c47a8d")


class UnsupportedMealTimeError(AuditError):
    """The archive cannot store an exact consumption instant for a simple meal."""


def snapshot(value):
    if not isinstance(value, dict) or not isinstance(value.get("meals"), list):
        raise AuditError("Нужен полный снимок истории с массивом meals.")
    cursor = value.get("cursor")
    if not isinstance(cursor, str) or CURSOR.fullmatch(cursor) is None or int(cursor) > MAX_CURSOR:
        raise AuditError("Нужен строковый курсор в каноническом формате.")
    by_id = {}
    for row in value["meals"]:
        identifier = row.get("id") if isinstance(row, dict) else None
        if not isinstance(identifier, str) or not identifier:
            raise AuditError("В снимке отсутствует идентификатор записи.")
        if identifier in by_id:
            raise AuditError("В снимке повторяется идентификатор записи.")
        by_id[identifier] = row
    return int(cursor), by_id


def same_json(before, after):
    pending = [(before, after)]
    while pending:
        left, right = pending.pop()
        if type(left) is not type(right):
            return False
        if isinstance(left, dict):
            if left.keys() != right.keys():
                return False
            pending.extend((value, right[key]) for key, value in left.items())
        elif isinstance(left, list):
            if len(left) != len(right):
                return False
            pending.extend(zip(left, right))
        elif left != right:
            return False
    return True


def validate_recorded_at(raw):
    match = RECORDED_AT.fullmatch(raw) if isinstance(raw, str) else None
    try:
        if match is not None:
            datetime.fromisoformat(match[1])
            return
    except ValueError:
        pass
    raise AuditError("У записи должно быть корректное время создания в UTC.")


def validate_date(raw):
    try:
        if isinstance(raw, str) and len(raw) == 10:
            parsed = date.fromisoformat(raw)
            if parsed.isoformat() == raw and 1900 <= parsed.year <= 2200:
                return
    except ValueError:
        pass
    raise AuditError("Дата записи должна быть календарной датой в пределах 1900–2200.")


def validate_grams(grams):
    if type(grams) is not int or not 1 <= grams <= MAX_GRAMS:
        raise AuditError("Нужна целая положительная масса порции в пределах контракта.")


def protein_from_density(grams, density):
    if density is None:
        return None
    if type(density) is not int or not 0 <= density <= MAX_PROTEIN_DENSITY:
        raise AuditError("Белок на 100 г должен быть целым числом в пределах контракта или null.")
    return (grams * density + 50) // 100


def validate_meal_id(identifier):
    if not isinstance(identifier, str) or MEAL_UUID.fullmatch(identifier) is None:
        raise AuditError("Нужен канонический UUID созданной записи.")


def match_create_command(command, current, identifier, *, timed=False):
    required = CREATE_FIELDS | {"consumed_at"} if timed else CREATE_FIELDS
    fields = SIMPLE_MEAL_FIELDS | {"consumed_at"} if timed else SIMPLE_MEAL_FIELDS
    if (not isinstance(command, dict) or not required <= command.keys()
            or command.keys() - required - {"protein_mg_per_100g"}):
        raise AuditError("Для возврата нужна команда создания простой записи питания.")
    if current.keys() != fields:
        raise AuditError("Снимок должен содержать простую запись с измеренной порцией.")
    name = api_name(command["name"])
    if name is None or name.strip() != name:
        raise AuditError("Название записи должно сохраняться при возврате дословно.")
    day = command["date"]
    validate_date(day)
    grams = command["grams"]
    validate_grams(grams)
    density = command.get("protein_mg_per_100g")
    protein_mg = protein_from_density(grams, density)
    validate_recorded_at(current["recorded_at"])
    body = {"name": name, "date": day, "grams": grams, "protein_mg_per_100g": density}
    expected = {**body, "id": identifier, "revision": 1, "recorded_at": current["recorded_at"], "protein_mg": protein_mg}
    if timed:
        stored_time = current["consumed_at"]
        stored = parse_timestamp(stored_time, "Время приёма в сохранённой записи")
        requested = parse_timestamp(command["consumed_at"], "Время приёма в команде")
        if not stored_time.endswith("Z") or requested != stored:
            raise AuditError("Точный момент в команде расходится со снимком в UTC.")
        expected["consumed_at"] = stored_time
        body["consumed_at"] = stored.isoformat().replace("+00:00", "Z")
    if not same_json(current, expected):
        raise AuditError("Команда создания, расчёт белка или первая ревизия расходятся со снимком.")
    return body, protein_mg


def plan_creation(identifier, current, command, stock_state, *, recipient=ARCHIVE_RECIPIENT):
    if recipient not in (ARCHIVE_RECIPIENT, LATELY_RECIPIENT):
        raise AuditError("Неизвестный получатель возврата записи.")
    if stock_state != {"status": "not_requested"}:
        raise AuditError("Для простой записи нужно подтверждение отсутствия складского списания.")
    timed = recipient == LATELY_RECIPIENT
    has_requested_time = isinstance(command, dict) and "consumed_at" in command
    if not timed and ("consumed_at" in current or has_requested_time):
        raise UnsupportedMealTimeError("Архивный получатель не сохраняет точное время простого приёма.")
    body, protein_mg = match_create_command(command, current, identifier, timed=timed)
    grams = body["grams"]
    if not timed:
        fields = {"food": body["name"], "portion": f"{grams} г"}
        if protein_mg is not None:
            fields["protein_g"] = protein_mg / 1000
        body = {"date": body["date"], "fields": fields}
    return grams, protein_mg, {"body": body, "idempotency_key": str(uuid5(RETURN_NAMESPACE, identifier))}


def plan(packet, *, recipient=ARCHIVE_RECIPIENT):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, командой и состоянием списания.")
    identifier = packet.get("created_meal_id")
    validate_meal_id(identifier)
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if after_cursor != before_cursor + 1:
        raise AuditError("Между снимками должно быть ровно одно событие журнала.")
    if before.keys() - after.keys() or after.keys() - before.keys() != {identifier}:
        raise AuditError("В снимках должна быть ровно одна заявленная новая запись.")
    if any(not same_json(row, after[key]) for key, row in before.items()):
        raise AuditError("Между снимками изменилась ранее сохранённая запись.")
    grams, protein_mg, command = plan_creation(
        identifier, after[identifier], packet.get("create_request"), packet.get("stock_state"),
        recipient=recipient,
    )
    return {
        "schema_version": 1, "cursor_advance": 1, "unchanged_meals": len(before), "new_meals": 1,
        "grams": grams, "protein_mg": protein_mg,
    }, command


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата одной записи питания")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками и командой создания")
    parser.add_argument("--recipient", choices=(ARCHIVE_RECIPIENT, LATELY_RECIPIENT), default=ARCHIVE_RECIPIENT,
                        help="формат получателя для проверки")
    options = parser.parse_args()
    try:
        report, _ = plan(read_export_file(options.path), recipient=options.recipient)
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
