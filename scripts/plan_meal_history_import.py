#!/usr/bin/env python3
"""Plan one native meal's creation, portion edit and hide from a checked export."""

import argparse
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from io import StringIO
import json
from pathlib import Path
import re
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, decimal_string, export_tables, exported_meals, read_export, read_export_file, real_amount, row_id, table_rows
from plan_meal_return import validate_date, validate_grams
from plan_portion_return import stored_protein
from plan_prime_meals import GO_WHITESPACE, api_name, exact_protein, linked_records, whole_grams


UNIX_EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)
MAX_UNIX = 253402300800  # Start of year 10000 UTC.
MICROSECONDS_PER_SECOND = 1_000_000
CHANGE_COUNT = 2
MAX_RAW_CELL_LENGTH = 8000
EXTRA_NUTRIENTS = ("calories", "fat_g", "carbs_g")
PROTEIN_FIELD = re.compile(r"[+-]?[0-9]+(?:[.,][0-9]+)?(?:[eE][+-]?[0-9]{1,3})?")
GRAM_SPACING = GO_WHITESPACE.replace("\v", "")


def valid_text(value, limit):
    return (isinstance(value, str) and 1 <= len(value) <= limit and value.strip() == value
            and "\x00" not in value and not any("\ud800" <= char <= "\udfff" for char in value))


def source_raw(raw):
    if (not isinstance(raw, list) or len(raw) != 11 or any(
        not isinstance(cell, str) or len(cell) > MAX_RAW_CELL_LENGTH or "\x00" in cell
        or any("\ud800" <= char <= "\udfff" for char in cell)
        for cell in raw
    )):
        raise AuditError("Нужен исходный массив записи из 11 корректных текстовых полей.")
    validate_date(raw[0])
    return raw


def embedded_json(row, field):
    value = row.get(field)
    if not isinstance(value, str):
        raise AuditError(f"В исходной строке отсутствует JSON-поле {field}.")
    return read_export(StringIO(value))


def revision_state(value):
    if not isinstance(value, dict) or value.keys() != {"raw", "active"} or type(value["active"]) is not bool:
        raise AuditError("Версия должна содержать исходную строку и явную видимость.")
    return {"raw": source_raw(value["raw"]), "active": value["active"]}


def source_timestamp(row, table, field):
    exact = real_amount(row, table, field)
    if exact is None or exact >= MAX_UNIX:
        raise AuditError("Время исходной версии находится за пределами поддерживаемых дат.")
    return exact


def format_timestamp(exact):
    numerator, denominator = exact.as_integer_ratio()
    microseconds = numerator * MICROSECONDS_PER_SECOND // denominator
    utc = UNIX_EPOCH + timedelta(microseconds=microseconds)
    return utc.isoformat(timespec="microseconds").replace("+00:00", "Z")


def projected_payload(raw):
    name = api_name(raw[3])
    if name is None:
        raise AuditError("Название исходной версии выходит за пределы контракта.")
    raw_grams = raw[4].strip(GO_WHITESPACE)
    if any(char.isspace() and char not in GRAM_SPACING for char in raw_grams):
        raise AuditError("Пробелы в исходной порции выходят за пределы контракта.")
    grams = whole_grams(raw_grams)
    validate_grams(grams)
    if any(raw[index] != "" for index in (5, 7, 8)):
        raise AuditError("В исходной версии есть дополнительные значения нутриентов.")
    if raw[6] != "" and PROTEIN_FIELD.fullmatch(raw[6].strip(GO_WHITESPACE)) is None:
        raise AuditError("Нужен точно представимый белок или пустое поле.")
    protein_g = real_amount({"protein_g": stored_protein(raw[6])}, "meal_records", "protein_g")
    protein = exact_protein(grams, protein_g)
    if protein is None:
        raise AuditError("Белок исходной версии нельзя точно перенести в миллиграммах.")
    return {"date": raw[0], "name": name, "grams": grams, "protein_mg_per_100g": protein[0]}, protein_g


def planned_version(state, exact, revision_id="", reason=""):
    payload, _ = projected_payload(state["raw"])
    return {
        "source_revision_id": revision_id,
        "reason": reason,
        "source_unix": decimal_string(exact),
        "changed_at": format_timestamp(exact),
        "active": state["active"],
        **payload,
        "source_raw": list(state["raw"]),
    }


def read_checkpoint(checkpoint):
    if not isinstance(checkpoint, dict) or checkpoint.keys() != {"source_record_id", "baseline", "revision_ids"}:
        raise AuditError("Нужна отдельная контрольная точка с ID записи, начальным состоянием и ID правок.")
    source_id, baseline, revision_ids = (checkpoint[key] for key in ("source_record_id", "baseline", "revision_ids"))
    if not valid_text(source_id, 200):
        raise AuditError("Некорректный ID исходной записи в контрольной точке.")
    if (not isinstance(baseline, dict) or baseline.keys() != {"raw", "active", "created_at"}
            or baseline["active"] is not True):
        raise AuditError("В контрольной точке нужна активная начальная версия исходной записи.")
    if (not isinstance(revision_ids, list) or len(revision_ids) != CHANGE_COUNT
            or any(not valid_text(identifier, 200) for identifier in revision_ids)
            or len(set(revision_ids)) != CHANGE_COUNT):
        raise AuditError("В контрольной точке нужны два разных ID исходных правок в порядке истории.")
    imported = source_timestamp(baseline, "checkpoint.baseline", "created_at")
    return source_id, {"raw": source_raw(baseline["raw"]), "active": True}, imported, revision_ids


def read_revisions(tables, source_id):
    revisions, seen = [], set()
    for row in table_rows(tables, "record_revisions"):
        identifier = row_id(row, "record_revisions", "id")
        target = row_id(row, "record_revisions", "record_id")
        if identifier in seen or not valid_text(identifier, 200):
            raise AuditError("В истории повторяется или повреждён ID правки.")
        seen.add(identifier)
        if target != source_id:
            continue
        reason = row.get("reason")
        if not valid_text(reason, 1000):
            raise AuditError("Некорректная причина исходной правки.")
        revisions.append((source_timestamp(row, "record_revisions", "created_at"), identifier, reason,
                          revision_state(embedded_json(row, "before_json")),
                          revision_state(embedded_json(row, "after_json"))))
    return sorted(revisions, key=lambda revision: (revision[0], revision[1]))


def verify_transitions(baseline, edit, hide):
    edit_before, edited = edit
    hidden_before, hidden = hide
    if baseline != edit_before or edited != hidden_before:
        raise AuditError("Начало или последовательность истории расходится с контрольной точкой.")
    old_raw, new_raw = baseline["raw"], edited["raw"]
    if (not edited["active"] or whole_grams(old_raw[4]) == whole_grams(new_raw[4])
            or any(old_raw[index] != new_raw[index] for index in range(len(old_raw)) if index not in (4, 6))):
        raise AuditError("Первая правка должна менять только измеренную порцию и её белок.")
    if hidden["active"] or hidden["raw"] != new_raw:
        raise AuditError("Вторая правка должна только скрывать запись.")


def verify_projection(record, meal, final):
    raw = final["raw"]
    if (source_raw(embedded_json(record, "raw_json")) != raw or meal.active is not final["active"]
            or meal.day != raw[0] or record.get("raw_date") != raw[0]):
        raise AuditError("Конец истории расходится с исходной записью, датой или видимостью.")
    _, protein_g = projected_payload(raw)
    if (meal.details.get("food") != raw[3].strip() or meal.details.get("portion") != raw[4].strip()
            or meal.nutrients["protein_g"] != protein_g or any(meal.nutrients[key] is not None for key in EXTRA_NUTRIENTS)):
        raise AuditError("Конец истории расходится с сохранённой проекцией порции или нутриентов.")


def verify_unlinked_meal(tables, source_id):
    if (linked_records(tables, "nutrition_consumptions", {source_id}, one_per_meal=True)
            or linked_records(tables, "nutrition_meal_enrichments", {source_id})
            or ("nutrition_meal_enrichment_history" in tables
                and linked_records(tables, "nutrition_meal_enrichment_history", {source_id}))):
        raise AuditError("Связанная или обогащённая запись требует отдельного переноса.")
    if "packaging_bindings" in tables:
        for row in table_rows(tables, "packaging_bindings"):
            kind = row_id(row, "packaging_bindings", "target_kind")
            target_id = row_id(row, "packaging_bindings", "target_id")
            if kind not in ("record", "purchase_item"):
                raise AuditError("Некорректный вид связи в tables.packaging_bindings.")
            if kind == "record" and target_id == source_id:
                raise AuditError("Запись с составом упаковки требует отдельного переноса.")


def plan(export, checkpoint):
    """Return offline aggregate evidence and a single verified import command."""
    source_id, baseline, imported, expected_ids = read_checkpoint(checkpoint)
    tables = export_tables(export)
    meals = list(exported_meals(tables))
    if len(meals) != 1 or meals[0].identifier != source_id or meals[0].day is None:
        raise AuditError("В полной выгрузке нужна одна датированная запись питания с контрольным ID.")
    meal = meals[0]
    record = next(row for row in table_rows(tables, "records") if row["id"] == source_id)
    if record.get("source") != "native" or source_timestamp(record, "records", "imported_at") != imported:
        raise AuditError("Нужны нативная запись и время создания, совпадающее с контрольной точкой.")
    verify_unlinked_meal(tables, source_id)

    revisions = read_revisions(tables, source_id)
    if [revision[1] for revision in revisions] != expected_ids:
        raise AuditError("Число или ID исходных правок расходятся с контрольной точкой.")
    first, second = revisions
    if first[0] < imported:
        raise AuditError("История правок начинается раньше создания исходной записи.")
    verify_transitions(baseline, first[3:], second[3:])
    verify_projection(record, meal, second[4])
    versions = [planned_version(baseline, imported)]
    versions.extend(planned_version(after, exact, identifier, reason)
                    for exact, identifier, reason, _before, after in revisions)
    return {
        "schema_version": 1, "scope": "all", "planned_meals": 1, "planned_versions": len(versions),
        "verified_source_revisions": len(revisions), "terminal_active": meal.active,
    }, {"source_record_id": source_id, "revisions": versions}


def synthetic_fixture():
    day = "2000-01-02"
    source_id = "native:64bd4b36-0b29-4b9e-9ef0-a4798b80df04"
    edit_id = "record_edit:d346eb46-6156-4efb-965e-ab923c27e2d9"
    hide_id = "record_visibility:acada2ae-972f-46a1-8332-6af77aa99255"
    created = Decimal("946771200.123456")
    initial = [day, "01:05", "", "Тестовый творог", "150 г", "", "18", "", "", "", "Вымышленная пометка"]
    corrected = list(initial)
    corrected[4], corrected[6] = "100 г", "12"
    before = {"raw": list(initial), "active": True}
    edited = {"raw": corrected, "active": True}
    hidden = {"raw": corrected, "active": False}
    tables = {
        "records": [{"id": source_id, "source": "native", "kind": "meal", "active": 0,
                     "observed_date": day, "raw_date": day, "raw_json": json.dumps(corrected), "imported_at": created}],
        "meal_records": [{"record_id": source_id, "food": corrected[3], "portion": corrected[4],
                          "calories": None, "protein_g": 12, "fat_g": None, "carbs_g": None}],
        "record_revisions": [
            {"id": edit_id, "record_id": source_id, "before_json": json.dumps(before), "after_json": json.dumps(edited),
             "reason": "Исправил граммовку", "created_at": Decimal("946771260.6543219")},
            {"id": hide_id, "record_id": source_id, "before_json": json.dumps(edited), "after_json": json.dumps(hidden),
             "reason": "Скрыл тестовую запись", "created_at": Decimal("946771320.987654")},
        ],
        "nutrition_consumptions": [], "nutrition_meal_enrichments": [],
    }
    return {"schema_version": 1, "scope": "all", "tables": tables}, {
        "source_record_id": source_id, "baseline": {"raw": initial, "active": True, "created_at": created},
        "revision_ids": [edit_id, hide_id],
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description="Проверить план переноса трёх версий одной исходной записи")
    parser.add_argument("path", nargs="?", type=Path, help="полный переносимый JSON-экспорт")
    parser.add_argument("--checkpoint", type=Path, help="отдельный JSON с ранее зафиксированной записью и ID правок")
    parser.add_argument("--synthetic-plan", action="store_true", help="вывести команду только для встроенной вымышленной истории")
    options = parser.parse_args(argv)
    if options.synthetic_plan and (options.path is not None or options.checkpoint is not None):
        parser.error("--synthetic-plan запускается без входных файлов")
    if not options.synthetic_plan and (options.path is None or options.checkpoint is None):
        parser.error("нужны полный экспорт и отдельная контрольная точка --checkpoint")
    try:
        if options.synthetic_plan:
            _, result = plan(*synthetic_fixture())
        else:
            result, _ = plan(read_export_file(options.path), read_export_file(options.checkpoint))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(result, indent=2, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
