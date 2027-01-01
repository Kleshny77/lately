#!/usr/bin/env python3
"""Plan an offline rehearsal for one fiscal receipt and one stock debit."""

import argparse
from datetime import datetime, timezone
from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
import re
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, exported_meals, read_export, read_export_file, real_amount, row_id, table_rows
from audit_prime_stock_servings import flag, item_id
from plan_prime_meals import GO_WHITESPACE, MAX_GRAMS, api_name, exact_protein, whole_grams


FISCAL_KEY = re.compile(r"([0-9]{1,20}):([0-9]{1,20}):([0-9]{1,20})")
TIMESTAMP = re.compile(
    r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?:\.([0-9]{1,9}))?(Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])"
)
MAX_INT64 = 2**63 - 1
OTHER_OPERATIONS = (
    "inventory_adjustments", "inventory_adjustment_history", "inventory_edible_basis",
    "inventory_stock_groups", "inventory_group_recounts", "inventory_group_recount_undos",
    "inventory_group_removals", "inventory_component_servings", "inventory_serving_history",
    "nutrition_batches", "nutrition_batch_adjustments", "nutrition_meal_components",
    "nutrition_serving_basis", "pantry_origins", "pantry_returns",
)


def single_row(tables, name):
    rows = table_rows(tables, name)
    if len(rows) != 1 or not isinstance(rows[0], dict):
        raise AuditError(f"В tables.{name} нужна ровно одна строка.")
    return rows[0]


def parse_timestamp(raw, label):
    match = TIMESTAMP.fullmatch(raw) if isinstance(raw, str) else None
    if match is None or match[3] == "-00:00":
        raise AuditError(f"{label} должно иметь формат RFC3339 с известным часовым поясом.")
    fraction = match[2] or ""
    if fraction[6:].strip("0"):
        raise AuditError(f"{label} должно иметь точность до микросекунд.")
    offset = "+00:00" if match[3] == "Z" else match[3]
    try:
        parsed = datetime.fromisoformat(match[1] + offset)
        parsed = parsed.replace(microsecond=int(fraction[:6].ljust(6, "0")))
        if parsed.astimezone(timezone.utc) == datetime.min.replace(tzinfo=timezone.utc):
            raise ValueError
    except (ValueError, OverflowError):
        raise AuditError(f"{label} выходит за пределы поддерживаемых дат.") from None
    return parsed


def exact_integer(amount, scale, minimum, maximum, label):
    if amount is not None:
        numerator, denominator = amount.as_integer_ratio()
        value, remainder = divmod(numerator * scale, denominator)
        if not remainder and minimum <= value <= maximum:
            return value
    raise AuditError(f"{label} не представимо без округления в допустимом диапазоне.")


def embedded_json(row, field, expected_type):
    value = row.get(field)
    parsed = read_export(StringIO(value)) if isinstance(value, str) else None
    if not isinstance(parsed, expected_type):
        raise AuditError(f"Некорректное поле {field}.")
    return parsed


def direct_stock_product(tables, item, position):
    for table in OTHER_OPERATIONS:
        if table_rows(tables, table):
            raise AuditError(f"Экспорт содержит дополнительные складские операции в tables.{table}.")
    configs = table_rows(tables, "inventory_lot_config")
    if len(configs) > 1:
        raise AuditError("У позиции покупки несколько складских настроек.")
    if configs:
        config = configs[0]
        if item_id(config, "inventory_lot_config", "item_id") != position or config.get("closed_at") != "":
            raise AuditError("Складские настройки относятся к другой или закрытой позиции.")
        if config.get("product_id") is not None:
            return row_id(config, "inventory_lot_config", "product_id")
    return row_id(item, "nutrition_purchase_items", "product_id")


def receipt_command(purchase, item, fiscal, purchased_at):
    fiscal_key = fiscal.get("receipt_key")
    key = FISCAL_KEY.fullmatch(fiscal_key) if isinstance(fiscal_key, str) else None
    if key is None:
        raise AuditError("Нужен фискальный ключ из трёх числовых строк.")
    unit = item.get("quantity_unit")
    if not isinstance(unit, str) or unit.strip().casefold() not in ("g", "г"):
        raise AuditError("Позиция покупки должна иметь количество в граммах.")
    received = real_amount(item, "nutrition_purchase_items", "quantity")
    received_milli = exact_integer(received, 1000, 1, MAX_INT64, "Количество покупки")
    price = real_amount(item, "nutrition_purchase_items", "price_rub")
    kopecks = None if price is None else exact_integer(price, 100, 0, MAX_INT64, "Цена позиции")
    name = api_name(item.get("name"))
    store = purchase.get("store")
    if isinstance(store, str):
        store = store.strip(GO_WHITESPACE)
    if name is None or (store != "" and api_name(store) is None):
        raise AuditError("Название позиции или магазина выходит за пределы контракта чека.")
    return {
        "fiscal_identity": dict(zip(("fn", "fd", "fp"), key.groups())),
        "purchased_at": purchased_at,
        "store_name": store,
        "items": [{
            "name": name, "quantity_milli": received_milli, "quantity_unit": "g", "line_total_kopecks": kopecks,
        }],
    }


def measured_debit(serving, consumption, meal):
    if flag(serving, "inventory_servings", "finish_lot"):
        raise AuditError("Списание всего остатка выходит за рамки переноса одной измеренной порции.")
    if consumption.get("portion_unit") != "g" or not flag(consumption, "nutrition_consumptions", "identity_confirmed"):
        raise AuditError("Нужно подтверждённое потребление в граммах.")
    if "batch_id" not in consumption or consumption["batch_id"] is not None:
        raise AuditError("Потребление должно списывать покупку напрямую.")
    lower = real_amount(consumption, "nutrition_consumptions", "portion_min")
    upper = real_amount(consumption, "nutrition_consumptions", "portion_max")
    if lower is None or lower != upper:
        raise AuditError("Списанию нужна точная величина.")
    basis = embedded_json(serving, "basis_json", dict)
    if basis.get("mode") != "amount" or basis.get("unit") != "g" or "allowed_lots" in basis:
        raise AuditError("Нужно прямое списание указанного количества граммов из одной позиции.")
    for field in ("amount_min", "amount_max"):
        if real_amount(basis, "inventory_servings.basis_json", field) != lower:
            raise AuditError("Исходное количество расхода расходится с сохранённым списанием.")
    grams = exact_integer(lower, 1, 1, MAX_GRAMS, "Масса порции")
    if whole_grams(meal.details.get("portion")) != grams:
        raise AuditError("Масса порции в дневнике расходится со списанием.")
    return grams


def meal_protein(tables, meal, consumption, grams):
    for row in table_rows(tables, "nutrition_meal_enrichments"):
        if row_id(row, "nutrition_meal_enrichments", "record_id") == meal.identifier:
            raise AuditError("В записи питания есть отдельное обогащение нутриентами.")
    if any(meal.nutrients[name] is not None for name in ("calories", "fat_g", "carbs_g")):
        raise AuditError("Запись питания содержит дополнительные значения нутриентов.")
    protein_g = meal.nutrients["protein_g"]
    known_protein = False
    for estimate in embedded_json(consumption, "estimates_json", list):
        if not isinstance(estimate, dict):
            raise AuditError("Некорректная строка estimates_json.")
        lower = real_amount(estimate, "nutrition_consumptions.estimates_json", "value_min")
        upper = real_amount(estimate, "nutrition_consumptions.estimates_json", "value_max")
        if lower is None and upper is None:
            continue
        if (known_protein or estimate.get("nutrient_code") != "protein" or estimate.get("unit") != "g"
                or lower is None or lower != upper or lower != protein_g):
            raise AuditError("Сохранённые нутриенты потребления нельзя перенести без потерь.")
        known_protein = True
    protein = exact_protein(grams, protein_g)
    if protein is None:
        raise AuditError("Сохранённый белок нельзя точно передать в миллиграммах.")
    return protein[0]


def plan(export, purchased_at, *, confirmed_consumed_at=None):
    tables = export_tables(export)
    purchase = single_row(tables, "nutrition_purchases")
    item = single_row(tables, "nutrition_purchase_items")
    fiscal = single_row(tables, "nutrition_receipt_keys")
    serving = single_row(tables, "inventory_servings")
    consumption = single_row(tables, "nutrition_consumptions")
    meals = list(exported_meals(tables))
    if len(meals) != 1 or not meals[0].active or meals[0].day is None:
        raise AuditError("В выгрузке нужна ровно одна активная запись питания с датой.")
    meal = meals[0]
    purchase_id = row_id(purchase, "nutrition_purchases", "id")
    position = item_id(item, "nutrition_purchase_items", "id")
    if (row_id(fiscal, "nutrition_receipt_keys", "purchase_id") != purchase_id
            or row_id(item, "nutrition_purchase_items", "purchase_id") != purchase_id
            or item_id(serving, "inventory_servings", "item_id") != position):
        raise AuditError("Фискальный ключ, позиция покупки и складская связь расходятся.")
    if (row_id(serving, "inventory_servings", "consumption_id") != row_id(consumption, "nutrition_consumptions", "id")
            or row_id(consumption, "nutrition_consumptions", "record_id") != meal.identifier):
        raise AuditError("Складская связь, потребление и запись питания расходятся.")
    product = direct_stock_product(tables, item, position)
    if row_id(consumption, "nutrition_consumptions", "product_id") != product:
        raise AuditError("Подтверждённый товар потребления расходится с позицией покупки.")
    products = table_rows(tables, "nutrition_products")
    if sum(isinstance(row, dict) and row.get("id") == product for row in products) != 1:
        raise AuditError("Для складской связи нужна одна сохранённая карточка товара.")
    for row in table_rows(tables, "nutrition_product_identity_history"):
        if row_id(row, "nutrition_product_identity_history", "product_id") == product:
            raise AuditError("У связанной карточки есть история изменений идентичности.")

    bought = parse_timestamp(purchased_at, "Время покупки")
    occurred_at = consumption.get("occurred_at")
    consumed = parse_timestamp(occurred_at, "Время исходного расхода")
    now = datetime.now(timezone.utc)
    if bought > now:
        raise AuditError("Время покупки должно быть в прошлом.")
    if consumed > now:
        raise AuditError("Время исходного расхода должно быть в прошлом.")
    if bought.date().isoformat() != purchase.get("purchased_on") or bought >= consumed or bought.date().isoformat() > meal.day:
        raise AuditError("Время покупки должно совпадать с датой чека и предшествовать расходу.")
    if consumed.date().isoformat() != meal.day:
        raise AuditError("Дата записи питания расходится с исходным временем потребления.")
    if confirmed_consumed_at is not None:
        confirmed = parse_timestamp(confirmed_consumed_at, "Подтверждённое время приёма")
        if confirmed != consumed:
            raise AuditError("Подтверждённое время приёма расходится с исходным временем потребления.")
        if "meal_time_evidence" in tables:
            for row in table_rows(tables, "meal_time_evidence"):
                if row_id(row, "meal_time_evidence", "record_id") == meal.identifier:
                    raise AuditError("В исходной записи время приёма отмечено как оценочное.")

    receipt = receipt_command(purchase, item, fiscal, purchased_at)
    grams = measured_debit(serving, consumption, meal)
    debited_milli = grams * 1000
    received_milli = receipt["items"][0]["quantity_milli"]
    if debited_milli > received_milli:
        raise AuditError("Измеренная порция превышает количество в позиции покупки.")
    name = api_name(meal.details.get("food"))
    if name is None:
        raise AuditError("Название записи питания выходит за пределы контракта.")
    density = meal_protein(tables, meal, consumption, grams)
    try:
        source_id = meal.identifier.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("Некорректный идентификатор записи питания.") from None

    meal_body = {"name": name, "date": meal.day, "grams": grams, "protein_mg_per_100g": density}
    if confirmed_consumed_at is not None:
        meal_body["consumed_at"] = occurred_at
    return {
        "schema_version": 1, "scope": "all", "quantity_unit": "g",
        "received_milli": received_milli, "debited_milli": debited_milli,
        "remaining_milli": received_milli - debited_milli,
    }, {
        "receipt": receipt,
        "meal": meal_body,
        "meal_key": "stock-meal-" + sha256(source_id).hexdigest(),
        "debit": {"quantity_milli": debited_milli, "quantity_unit": "g"},
    }


def main():
    parser = argparse.ArgumentParser(description="Сверить план переноса одного чека и списания")
    parser.add_argument("path", type=Path, help="полный переносимый JSON-экспорт")
    parser.add_argument("--purchased-at", required=True, help="подтверждённое время покупки в формате RFC3339")
    parser.add_argument("--confirmed-consumed-at", metavar="RFC3339", help="подтверждённое время приёма с часовым поясом")
    args = parser.parse_args()
    try:
        report, _ = plan(read_export_file(args.path), args.purchased_at, confirmed_consumed_at=args.confirmed_consumed_at)
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
