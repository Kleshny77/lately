#!/usr/bin/env python3
"""Summarize directly linked purchase servings from a full PRIME JSON export."""

import argparse
from collections import Counter
from decimal import Decimal, localcontext
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import (
    AuditError, decimal_string, export_tables, read_export_file, real_amount, reject_nonfinite, row_id,
    sum_precision, table_rows, unique_object,
)


STOCK_UNITS = {"g", "ml", "package", "piece", "unknown"}


def item_id(row, table, field):
    identifier = row.get(field) if isinstance(row, dict) else None
    if type(identifier) is not int or not 0 < identifier < 2**63:
        raise AuditError(f"Некорректное поле tables.{table}.{field}.")
    return identifier


def index_rows(tables, name, key="id", read_id=row_id):
    indexed = {}
    for row in table_rows(tables, name):
        identifier = read_id(row, name, key)
        if identifier in indexed:
            raise AuditError(f"В tables.{name} повторяется {key}.")
        indexed[identifier] = row
    return indexed


def related(indexed, identifier, name):
    try:
        return indexed[identifier]
    except KeyError:
        raise AuditError(f"Не найдена связанная строка в tables.{name}.") from None


def flag(row, table, field):
    value = row.get(field)
    if type(value) is not int or value not in (0, 1):
        raise AuditError(f"Поле tables.{table}.{field} должно содержать 0 или 1.")
    return value == 1


def explicit_lot_ids(serving, selected, lot_ids):
    raw = serving.get("basis_json")
    if not isinstance(raw, str):
        raise AuditError("Поле tables.inventory_servings.basis_json должно содержать JSON-объект.")
    try:
        basis = json.loads(raw, object_pairs_hook=unique_object, parse_constant=reject_nonfinite)
    except (ValueError, RecursionError, AuditError):
        raise AuditError("Поле tables.inventory_servings.basis_json содержит повреждённый JSON.") from None
    if not isinstance(basis, dict):
        raise AuditError("Поле tables.inventory_servings.basis_json должно содержать JSON-объект.")
    allowed = basis.get("allowed_lots", [])
    if not isinstance(allowed, list):
        raise AuditError("Поле inventory_servings.basis_json.allowed_lots должно содержать список.")
    items = set()
    for lot in allowed:
        identifier = lot_ids.get(lot) if isinstance(lot, str) else None
        if identifier is None or identifier in items:
            raise AuditError("В allowed_lots есть повторяющаяся или повреждённая ссылка на позицию покупки.")
        items.add(identifier)
    if items and selected not in items:
        raise AuditError("В непустом allowed_lots отсутствует основная позиция покупки.")
    return items


def serving_bounds(consumption, finished):
    unit = consumption.get("portion_unit")
    if not isinstance(unit, str) or unit not in STOCK_UNITS:
        raise AuditError("Некорректное поле tables.nutrition_consumptions.portion_unit.")
    lower = real_amount(consumption, "nutrition_consumptions", "portion_min")
    upper = real_amount(consumption, "nutrition_consumptions", "portion_max")
    if lower is None and upper is None:
        if not finished:
            raise AuditError("Неизвестное количество допускается только при списании всего остатка.")
        return None
    if lower is None or upper is None or lower > upper:
        raise AuditError("Порция должна содержать обе границы количества по порядку или два null.")
    if unit == "unknown":
        raise AuditError("Для известной порции нужна сохранённая единица g, ml, package или piece.")
    return unit, lower, upper


def audit(export):
    tables = export_tables(export)
    servings = index_rows(tables, "inventory_servings", key="consumption_id")
    records = index_rows(tables, "records")
    consumptions = index_rows(tables, "nutrition_consumptions")
    consumption_counts = Counter(
        row["record_id"] for row in consumptions.values() if isinstance(row.get("record_id"), str)
    )
    items = index_rows(tables, "nutrition_purchase_items", read_id=item_id)
    purchases = index_rows(tables, "nutrition_purchases")
    lot_ids = {f"purchase-item:{identifier}": identifier for identifier in items}

    report = {
        "schema_version": 1, "scope": "all",
        "total_servings": len(servings), "active_servings": 0, "inactive_servings": 0,
        "exact": 0, "ranged": 0, "unknown": 0,
        "finish_lot": 0, "multiple_allowed_lots": 0,
    }
    by_unit = {}
    with localcontext() as context:
        context.prec = sum_precision(len(servings))
        for consumption_id, serving in servings.items():
            consumption = related(consumptions, consumption_id, "nutrition_consumptions")
            record_id = row_id(consumption, "nutrition_consumptions", "record_id")
            record = related(records, record_id, "records")
            if record.get("kind") != "meal":
                raise AuditError("Складское списание связано с записью другого типа.")
            if consumption_counts[record_id] != 1:
                raise AuditError("Запись питания складского списания связана с несколькими потреблениями.")

            selected = item_id(serving, "inventory_servings", "item_id")
            allowed = explicit_lot_ids(serving, selected, lot_ids)
            for identifier in allowed | {selected}:
                item = related(items, identifier, "nutrition_purchase_items")
                purchase_id = row_id(item, "nutrition_purchase_items", "purchase_id")
                related(purchases, purchase_id, "nutrition_purchases")

            active = flag(record, "records", "active")
            finished = flag(serving, "inventory_servings", "finish_lot")
            multiple = len(allowed) > 1
            if finished and multiple:
                raise AuditError("При списании всего остатка допустима только одна позиция покупки.")
            bounds = serving_bounds(consumption, finished)
            if not active:
                report["inactive_servings"] += 1
                continue
            report["active_servings"] += 1
            if finished:
                report["finish_lot"] += 1
            if multiple:
                report["multiple_allowed_lots"] += 1
            if bounds is None:
                report["unknown"] += 1
                continue
            unit, lower, upper = bounds
            report["exact" if lower == upper else "ranged"] += 1
            totals = by_unit.setdefault(unit, {"known_count": 0, "min_sum": Decimal(0), "max_sum": Decimal(0)})
            totals["known_count"] += 1
            totals["min_sum"] += lower
            totals["max_sum"] += upper

    report["by_unit"] = {
        unit: {
            "known_count": totals["known_count"],
            "min_sum": decimal_string(totals["min_sum"]),
            "max_sum": decimal_string(totals["max_sum"]),
        }
        for unit, totals in sorted(by_unit.items())
    }
    return report


def main():
    parser = argparse.ArgumentParser(description="Сверить складские списания из полного JSON-экспорта PRIME")
    parser.add_argument("path", type=Path, help="файл переносимого экспорта PRIME")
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
