#!/usr/bin/env python3
"""Plan two independent fiscal receipts and measured stock debits offline."""

import argparse
from decimal import Decimal
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, exported_meals, read_export_file, real_amount, row_id, table_rows
from audit_prime_stock_servings import index_rows, item_id
from plan_prime_meals import api_name
from plan_stock_lot import FISCAL_KEY, MAX_INT64, OTHER_OPERATIONS, embedded_json, exact_integer, parse_timestamp, plan as plan_single_lot


CHAIN_COUNT = 2
EMPTY_SINGLE_TABLES = (*OTHER_OPERATIONS, "nutrition_meal_enrichments", "nutrition_product_identity_history")
CHAIN_TABLES = (
    "records", "meal_records", "nutrition_purchases", "nutrition_receipt_keys", "nutrition_purchase_items",
    "inventory_lot_config", "inventory_servings", "nutrition_consumptions", "nutrition_products",
    "nutrition_purchase_item_originals",
)
KNOWN_TABLES = frozenset((*CHAIN_TABLES, *EMPTY_SINGLE_TABLES))


def gram_unit(raw):
    if not isinstance(raw, str) or raw.strip().casefold() not in ("g", "г"):
        raise AuditError("Для позиции и её фасовки нужны граммы.")
    return "g"


def verify_original(row, item, product_id, config):
    original = embedded_json(row, "original_json", dict)
    if original.get("gtin") not in (None, "") or original.get("identity_needs_review"):
        raise AuditError("В исходной строке чека требуется отдельная сверка идентичности.")
    gram_unit(original.get("quantity_unit"))
    if original.get("product_id") not in (None, product_id) or original.get("name") != item.get("name"):
        raise AuditError("Исходная строка чека расходится с текущей позицией.")
    for field in ("quantity", "price_rub"):
        if real_amount(original, "nutrition_purchase_item_originals.original_json", field) != real_amount(
            item, "nutrition_purchase_items", field,
        ):
            raise AuditError("Масса или цена расходится с исходной строкой чека.")
    if "package_size" in original or "package_unit" in original:
        gram_unit(original.get("package_unit"))
        if (real_amount(original, "nutrition_purchase_item_originals.original_json", "package_size")
                != real_amount(config, "inventory_lot_config", "package_size")):
            raise AuditError("Фасовка расходится с исходной строкой чека.")
    match = original.get("identity_at_import")
    if (not isinstance(match, dict) or match.keys() != {"product_id", "status", "candidate_product_ids", "basis"}
            or match.get("product_id") != product_id or match.get("status") != "linked"
            or match.get("candidate_product_ids") != [product_id]
            or match.get("basis") not in ("explicit_product", "receipt_name_and_size")):
        raise AuditError("Связь товара расходится с подтверждением в исходной строке чека.")


def product_variant(product, item, config, product_id):
    if product.get("gtin") not in (None, "") or product.get("variant") != "":
        raise AuditError("GTIN или отдельное описание варианта требуют отдельного переноса.")
    if any(row.get("identity_needs_review") for row in (product, item, config)):
        raise AuditError("Идентичность позиции требует проверки до переноса.")
    if "product_id" not in config or config["product_id"] not in (None, product_id) or config.get("closed_at") != "":
        raise AuditError("Настройки фасовки указывают на другой товар или закрытую партию.")
    brand = api_name(product.get("brand"))
    name = api_name(product.get("name"))
    if brand is None or name is None:
        raise AuditError("Нужны подтверждённые марка и название товара.")
    package_unit = gram_unit(config.get("package_unit"))
    package_quantity = exact_integer(real_amount(config, "inventory_lot_config", "package_size"),
                                     1000, 1, MAX_INT64, "Масса упаковки")
    return {"brand": brand, "name": name, "package_quantity_milli": package_quantity, "package_unit": package_unit}


def verify_coverage(rows, expected, table):
    if rows.keys() != expected:
        raise AuditError(f"В tables.{table} нужна одна связанная строка для каждой цепочки без лишних строк.")


def preflight(export, purchased_at_by_purchase_id):
    tables = export_tables(export)
    if "attachments" in export and export["attachments"] != []:
        raise AuditError("Оригиналы вложений нужно перенести отдельно.")
    if any(rows != [] for table, rows in tables.items() if table not in KNOWN_TABLES):
        raise AuditError("В экспорте есть непустые или повреждённые неподдерживаемые таблицы.")
    for table in EMPTY_SINGLE_TABLES:
        if table_rows(tables, table):
            raise AuditError(f"В tables.{table} есть операции или история вне поддерживаемой цепочки.")

    meals = list(exported_meals(tables))
    if len(meals) != CHAIN_COUNT or any(not meal.active or meal.day is None for meal in meals):
        raise AuditError("Нужны две активные датированные записи питания.")
    meal_ids = {meal.identifier for meal in meals}
    records = index_rows(tables, "records")
    verify_coverage(records, meal_ids, "records")
    meal_rows = index_rows(tables, "meal_records", key="record_id")

    purchases = index_rows(tables, "nutrition_purchases")
    if len(purchases) != CHAIN_COUNT:
        raise AuditError("В выгрузке должны быть два разных чека.")
    if not isinstance(purchased_at_by_purchase_id, dict) or purchased_at_by_purchase_id.keys() != purchases.keys():
        raise AuditError("Нужно подтверждённое время для каждого из двух чеков без лишних ID.")
    for purchased_at in purchased_at_by_purchase_id.values():
        parse_timestamp(purchased_at, "Подтверждённое время покупки")

    keys = index_rows(tables, "nutrition_receipt_keys", key="receipt_key")
    if any(FISCAL_KEY.fullmatch(key) is None for key in keys):
        raise AuditError("Нужны фискальные ключи из трёх числовых строк.")
    fiscal_by_purchase = index_rows(tables, "nutrition_receipt_keys", key="purchase_id")
    items = index_rows(tables, "nutrition_purchase_items", read_id=item_id)
    items_by_purchase = index_rows(tables, "nutrition_purchase_items", key="purchase_id")
    verify_coverage(fiscal_by_purchase, purchases.keys(), "nutrition_receipt_keys")
    verify_coverage(items_by_purchase, purchases.keys(), "nutrition_purchase_items")

    configs = index_rows(tables, "inventory_lot_config", key="item_id", read_id=item_id)
    servings = index_rows(tables, "inventory_servings", key="item_id", read_id=item_id)
    servings_by_consumption = index_rows(tables, "inventory_servings", key="consumption_id")
    consumptions = index_rows(tables, "nutrition_consumptions")
    consumptions_by_meal = index_rows(tables, "nutrition_consumptions", key="record_id")
    verify_coverage(configs, items.keys(), "inventory_lot_config")
    verify_coverage(servings, items.keys(), "inventory_servings")
    verify_coverage(servings_by_consumption, consumptions.keys(), "inventory_servings")
    verify_coverage(consumptions_by_meal, meal_ids, "nutrition_consumptions")

    products = index_rows(tables, "nutrition_products")
    purchase_products = {row_id(item, "nutrition_purchase_items", "product_id") for item in items.values()}
    if len(purchase_products) != CHAIN_COUNT:
        raise AuditError("Каждой цепочке нужна своя исходная карточка товара.")
    verify_coverage(products, purchase_products, "nutrition_products")

    originals = (index_rows(tables, "nutrition_purchase_item_originals", key="item_id", read_id=item_id)
                 if "nutrition_purchase_item_originals" in tables else {})
    if not originals.keys() <= items.keys():
        raise AuditError("Исходная строка чека ссылается на отсутствующую позицию.")

    prepared = []
    variant_keys = set()
    for _, fiscal in sorted(keys.items()):
        purchase_id = row_id(fiscal, "nutrition_receipt_keys", "purchase_id")
        item = items_by_purchase[purchase_id]
        position = item_id(item, "nutrition_purchase_items", "id")
        serving, config = servings[position], configs[position]
        consumption_id = row_id(serving, "inventory_servings", "consumption_id")
        consumption = consumptions[consumption_id]
        meal_id = row_id(consumption, "nutrition_consumptions", "record_id")
        product_id = row_id(item, "nutrition_purchase_items", "product_id")
        if row_id(consumption, "nutrition_consumptions", "product_id") != product_id:
            raise AuditError("Списание указывает на товар другой цепочки.")
        product = products[product_id]
        variant = product_variant(product, item, config, product_id)
        variant_key = (variant["brand"].casefold(), variant["name"].casefold(),
                       variant["package_quantity_milli"], variant["package_unit"])
        if variant_key in variant_keys:
            raise AuditError("Две исходные карточки совпадают по марке, названию и фасовке.")
        variant_keys.add(variant_key)
        if position in originals:
            verify_original(originals[position], item, product_id, config)
        single_tables = {
            **{table: [] for table in EMPTY_SINGLE_TABLES},
            "nutrition_purchases": [purchases[purchase_id]], "nutrition_receipt_keys": [fiscal],
            "nutrition_purchase_items": [item], "inventory_lot_config": [config], "inventory_servings": [serving],
            "nutrition_consumptions": [consumption], "nutrition_products": [product],
            "records": [records[meal_id]], "meal_records": [meal_rows[meal_id]],
        }
        source = {"purchase_id": purchase_id, "item_id": position, "consumption_id": consumption_id,
                  "meal_id": meal_id, "product_id": product_id}
        prepared.append((source, {"variant": variant}, {**export, "tables": single_tables}))
    return prepared


def plan(export, purchased_at_by_purchase_id):
    """Return only fully checked chains in stable fiscal-key order."""
    prepared = preflight(export, purchased_at_by_purchase_id)
    chains = []
    for source, identity, single_export in prepared:
        stock, commands = plan_single_lot(single_export, purchased_at_by_purchase_id[source["purchase_id"]])
        commands["receipt"]["items"][0]["identity"] = identity
        chains.append({"source": source, "stock": stock, "commands": commands})
    totals = {field: sum(chain["stock"][field] for chain in chains)
              for field in ("received_milli", "debited_milli", "remaining_milli")}
    return {"schema_version": 1, "scope": "all", "quantity_unit": "g", "planned_chains": len(chains), **totals}, chains


def synthetic_fixture():
    day = "2000-01-02"
    name, brand = "Тестовый творог", "Вымышленная марка"
    tables = {name: [] for name in (*EMPTY_SINGLE_TABLES, *CHAIN_TABLES)}
    times = {}
    for position, fd, size, grams, protein in ((1, "41", 150, 121, "4.84"), (2, "42", 300, 181, "7.24")):
        purchase_id, product_id = f"synthetic-purchase-{fd}", f"synthetic-product-{size}"
        meal_id, consumption_id = f"synthetic-meal-{fd}", f"synthetic-consumption-{fd}"
        times[purchase_id] = f"{day}T0{position}:00:00+03:00"
        item = {"product_id": product_id, "name": name, "quantity": 300, "quantity_unit": "г", "price_rub": 100}
        original = {**item, "package_size": size, "package_unit": "g", "receipt_text": name,
                    "identity_at_import": {"status": "linked", "basis": "explicit_product", "product_id": product_id,
                                           "candidate_product_ids": [product_id]}}
        tables["nutrition_purchases"].append({"id": purchase_id, "purchased_on": day, "store": "Тестовый магазин"})
        tables["nutrition_receipt_keys"].append({"purchase_id": purchase_id, "receipt_key": f"00001:{fd}:00003"})
        tables["nutrition_purchase_items"].append({**item, "id": position, "purchase_id": purchase_id})
        tables["nutrition_purchase_item_originals"].append({"item_id": position, "original_json": json.dumps(original)})
        tables["nutrition_products"].append({"id": product_id, "name": name, "brand": brand, "variant": "", "gtin": None})
        tables["inventory_lot_config"].append({"item_id": position, "product_id": None, "closed_at": "",
                                               "package_size": size, "package_unit": "g"})
        tables["inventory_servings"].append({
            "item_id": position, "consumption_id": consumption_id, "finish_lot": 0,
            "basis_json": json.dumps({"mode": "amount", "unit": "g", "amount_min": grams, "amount_max": grams}),
        })
        tables["nutrition_consumptions"].append({
            "id": consumption_id, "record_id": meal_id, "product_id": product_id, "batch_id": None,
            "occurred_at": f"{day}T1{position}:00:00+03:00", "identity_confirmed": 1,
            "portion_min": grams, "portion_max": grams, "portion_unit": "g",
            "estimates_json": f'[{{"nutrient_code":"protein","value_min":{protein},"value_max":{protein},"unit":"g"}}]',
        })
        tables["records"].append({"id": meal_id, "kind": "meal", "observed_date": day, "active": 1})
        tables["meal_records"].append({"record_id": meal_id, "food": name, "portion": f"{grams} г",
                                      "calories": None, "protein_g": Decimal(protein), "fat_g": None, "carbs_g": None})
    return {"schema_version": 1, "scope": "all", "tables": tables}, times


def main(argv=None):
    parser = argparse.ArgumentParser(description="Проверить план переноса двух чеков и складских расходований")
    parser.add_argument("path", type=Path, help="полный переносимый JSON-экспорт")
    parser.add_argument("--purchased-at-map", type=Path, required=True, help="JSON с подтверждённым временем по ID покупки")
    options = parser.parse_args(argv)
    try:
        report, _ = plan(read_export_file(options.path), read_export_file(options.purchased_at_map))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
