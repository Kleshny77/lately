#!/usr/bin/env python3
"""Summarize the stored meal projection of a complete PRIME JSON export."""

import argparse
from collections import defaultdict
from datetime import date
from decimal import Decimal, DecimalException, localcontext
import json
from pathlib import Path
import sys


NUTRIENTS = ("calories", "protein_g", "fat_g", "carbs_g")
RECORD_KINDS = {"meal", "weight", "workout", "activity", "journal"}
MAX_SQLITE_REAL = Decimal("1.7976931348623157e308")
MAX_SQLITE_REAL_SCALE = 324


class AuditError(Exception):
    pass


class DayTotals:
    def __init__(self):
        self.meal_count = 0
        self.known = dict.fromkeys(NUTRIENTS, 0)
        self.totals = dict.fromkeys(NUTRIENTS, Decimal(0))

    def add(self, nutrients):
        self.meal_count += 1
        for name, amount in zip(NUTRIENTS, nutrients):
            if amount is not None:
                self.known[name] += 1
                self.totals[name] += amount

    def report(self):
        return {
            "meal_count": self.meal_count,
            "nutrients": {
                name: {
                    "known_count": self.known[name],
                    "sum": decimal_string(self.totals[name]) if self.known[name] else None,
                }
                for name in NUTRIENTS
            },
        }


def decimal_string(amount):
    text = format(amount, "f")
    return text.rstrip("0").rstrip(".") if "." in text else text


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise AuditError("В JSON повторяется имя поля.")
        result[key] = value
    return result


def reject_nonfinite(_):
    raise AuditError("В JSON содержится бесконечность или NaN.")


def read_export(stream):
    try:
        return json.load(stream, parse_float=Decimal, parse_constant=reject_nonfinite, object_pairs_hook=unique_object)
    except (ValueError, DecimalException, RecursionError):
        raise AuditError("Файл экспорта PRIME содержит некорректный JSON.") from None


def table_rows(tables, name):
    rows = tables.get(name)
    if not isinstance(rows, list):
        raise AuditError(f"В экспорте отсутствует или повреждена таблица tables.{name}.")
    return rows


def row_id(row, table, field):
    identifier = row.get(field) if isinstance(row, dict) else None
    if not isinstance(identifier, str) or not identifier or identifier.strip() != identifier:
        raise AuditError(f"Некорректное поле tables.{table}.{field}.")
    return identifier


def meal_record(row):
    active = row.get("active")
    if type(active) is not int or active not in (0, 1):
        raise AuditError("Поле tables.records.active должно содержать 0 или 1.")
    if "observed_date" not in row:
        raise AuditError("Отсутствует поле tables.records.observed_date.")
    day = row["observed_date"]
    if day is not None:
        try:
            if not isinstance(day, str) or len(day) != 10 or date.fromisoformat(day).isoformat() != day:
                raise ValueError
        except ValueError:
            raise AuditError("Поле tables.records.observed_date должно содержать дату YYYY-MM-DD или null.") from None
    return active == 1, day


def meal_amount(row, name):
    if name not in row:
        raise AuditError(f"Отсутствует поле tables.meal_records.{name}.")
    amount = row[name]
    if amount is None:
        return None
    if type(amount) is int:
        amount = Decimal(amount)
    if not isinstance(amount, Decimal) or not amount.is_finite() or not 0 <= amount <= MAX_SQLITE_REAL:
        raise AuditError(f"Поле tables.meal_records.{name} должно содержать неотрицательное число SQLite REAL или null.")
    if amount.is_zero():
        return Decimal(0)
    if amount.as_tuple().exponent < -MAX_SQLITE_REAL_SCALE:
        raise AuditError(f"Поле tables.meal_records.{name} выходит за точность SQLite REAL.")
    return amount


def audit(export):
    if not isinstance(export, dict) or type(export.get("schema_version")) is not int or export["schema_version"] != 1:
        raise AuditError("Поддерживается только переносимый JSON-экспорт PRIME версии 1.")
    if export.get("scope") != "all" or "selection" in export:
        raise AuditError("Нужен полный экспорт PRIME (scope=all).")
    tables = export.get("tables")
    if not isinstance(tables, dict):
        raise AuditError("В экспорте отсутствует или повреждён объект tables.")

    records = {}
    expected_meals = 0
    for row in table_rows(tables, "records"):
        identifier = row_id(row, "records", "id")
        if identifier in records:
            raise AuditError("В tables.records повторяется ID записи.")
        kind = row.get("kind")
        if not isinstance(kind, str) or kind not in RECORD_KINDS:
            raise AuditError("Некорректное поле tables.records.kind.")
        records[identifier] = meal_record(row) if kind == "meal" else None
        expected_meals += kind == "meal"

    meals = table_rows(tables, "meal_records")
    seen = set()
    days = defaultdict(DayTotals)
    undated = DayTotals()
    inactive = 0
    with localcontext() as context:
        # SQLite REAL amounts may span hundreds of decimal places. Leave enough
        # digits for both the smallest input place and a carry across all rows.
        context.prec = MAX_SQLITE_REAL.adjusted() + 1 + MAX_SQLITE_REAL_SCALE + len(str(len(meals)))
        for row in meals:
            identifier = row_id(row, "meal_records", "record_id")
            if identifier in seen:
                raise AuditError("В tables.meal_records повторяется ID записи.")
            seen.add(identifier)
            record = records.get(identifier)
            if record is None:
                raise AuditError("Строка tables.meal_records не связана с записью питания в tables.records.")
            active, day = record
            nutrients = [meal_amount(row, name) for name in NUTRIENTS]
            if active:
                totals = undated if day is None else days[day]
                totals.add(nutrients)
            else:
                inactive += 1
    if len(seen) != expected_meals:
        raise AuditError("Записи питания из tables.records не хватает строки в tables.meal_records.")

    return {
        "schema_version": 1,
        "scope": "all",
        "total_meals": expected_meals,
        "inactive_meals": inactive,
        "days": {day: totals.report() for day, totals in sorted(days.items())},
        "undated": undated.report(),
    }


def main():
    parser = argparse.ArgumentParser(description="Сверить питание из полного JSON-экспорта PRIME")
    parser.add_argument("path", type=Path, help="файл переносимого экспорта PRIME")
    options = parser.parse_args()
    try:
        with options.path.open(encoding="utf-8") as stream:
            report = audit(read_export(stream))
    except OSError:
        print("Не удалось прочитать файл экспорта PRIME.", file=sys.stderr)
        return 1
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
