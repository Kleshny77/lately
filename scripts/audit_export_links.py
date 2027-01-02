#!/usr/bin/env python3
"""Check supported meal, stock, revision and original links in one portable JSON export."""

import argparse
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_attachments import attachment_id, audit as audit_attachments
from audit_prime_meals import AuditError, export_tables, exported_meals, read_export_file, real_amount, row_id, table_rows
from audit_prime_stock_servings import audit as audit_servings, flag, index_rows, item_id, related
from plan_meal_return import validate_date
from plan_stock_lot import FISCAL_KEY, embedded_json, measured_debit


SUPPORTED_TABLES = frozenset({
    "records", "meal_records", "record_revisions", "nutrition_purchases", "nutrition_receipt_keys",
    "nutrition_purchase_items", "nutrition_products", "inventory_lot_config", "inventory_servings",
    "nutrition_consumptions", "nutrition_purchase_item_originals", "private_attachments",
})


def require_gram_unit(value):
    if not isinstance(value, str) or value.strip().casefold() not in ("g", "г"):
        raise AuditError("Для позиции и фасовки нужны граммы.")


def checked_lot(item, config, products):
    require_gram_unit(item.get("quantity_unit"))
    require_gram_unit(config.get("package_unit"))
    received = real_amount(item, "nutrition_purchase_items", "quantity")
    package_size = real_amount(config, "inventory_lot_config", "package_size")
    if not received or not package_size or config.get("closed_at") != "":
        raise AuditError("Нужны положительные количества и открытая партия с явной фасовкой.")
    item_product = item.get("product_id")
    lot_product = config.get("product_id")
    if item_product is not None:
        item_product = row_id(item, "nutrition_purchase_items", "product_id")
        related(products, item_product, "nutrition_products")
    if lot_product is not None:
        lot_product = row_id(config, "inventory_lot_config", "product_id")
        related(products, lot_product, "nutrition_products")
    if item_product is not None and lot_product is not None and item_product != lot_product:
        raise AuditError("Фасовка партии указывает на другой товар позиции покупки.")
    product = lot_product or item_product
    if product is None:
        raise AuditError("У позиции и партии нет однозначной связи с товаром.")
    return product, received


def verify_recorded_package(evidence, config, source):
    if evidence.get("package_size") is not None or evidence.get("package_unit") not in (None, ""):
        require_gram_unit(evidence.get("package_unit"))
        size = real_amount(evidence, source, "package_size")
        if size != real_amount(config, "inventory_lot_config", "package_size"):
            raise AuditError(f"Фасовка в {source} расходится с настройкой партии.")


def verify_original_purchase_links(tables, lots, configs):
    if "nutrition_purchase_item_originals" not in tables:
        return 0
    name = "nutrition_purchase_item_originals"
    originals = index_rows(tables, name, key="item_id", read_id=item_id)
    for identifier, row in originals.items():
        product, _received = related(lots, identifier, "nutrition_purchase_items")
        original = embedded_json(row, "original_json", dict)
        identity = original.get("identity_at_import")
        if identity is not None and not isinstance(identity, dict):
            raise AuditError("Некорректная идентичность в исходной строке чека.")
        linked_product = identity.get("product_id") if identity is not None else None
        if any(value not in (None, product) for value in (original.get("product_id"), linked_product)):
            raise AuditError("Исходная строка чека указывает на другой товар позиции.")
        verify_recorded_package(original, configs[identifier], "nutrition_purchase_item_originals.original_json")
    return len(originals)


def verify_stock_links(tables, purchases, products, consumptions, meals, stock):
    fiscal_keys = index_rows(tables, "nutrition_receipt_keys", key="receipt_key")
    if any(FISCAL_KEY.fullmatch(key) is None for key in fiscal_keys):
        raise AuditError("Фискальный ключ должен состоять из трёх числовых строк.")
    receipt_by_purchase = index_rows(tables, "nutrition_receipt_keys", key="purchase_id")
    if receipt_by_purchase.keys() != purchases.keys():
        raise AuditError("У каждой покупки должен быть один фискальный ключ без лишних ссылок.")

    items = index_rows(tables, "nutrition_purchase_items", read_id=item_id)
    items_by_purchase = set()
    configs = index_rows(tables, "inventory_lot_config", key="item_id", read_id=item_id)
    if configs.keys() != items.keys():
        raise AuditError("У каждой позиции нужна одна фасовка без осиротевших настроек партии.")
    lots = {}
    for identifier, item in items.items():
        purchase_id = row_id(item, "nutrition_purchase_items", "purchase_id")
        related(purchases, purchase_id, "nutrition_purchases")
        items_by_purchase.add(purchase_id)
        lots[identifier] = checked_lot(item, configs[identifier], products)
    if items_by_purchase != purchases.keys():
        raise AuditError("У части фискальных чеков отсутствуют позиции.")

    servings = index_rows(tables, "inventory_servings", key="consumption_id")
    if servings.keys() != consumptions.keys():
        raise AuditError("Для проверяемых потреблений нужны прямые складские связи без осиротевших строк.")
    if stock["inactive_servings"]:
        raise AuditError("Поддерживаются только списания, связанные с активными приёмами.")
    debited_by_position = {}
    for consumption_id, serving in servings.items():
        consumption = consumptions[consumption_id]
        product_id = row_id(consumption, "nutrition_consumptions", "product_id")
        related(products, product_id, "nutrition_products")
        position = item_id(serving, "inventory_servings", "item_id")
        lot_product, received = related(lots, position, "nutrition_purchase_items")
        if product_id != lot_product:
            raise AuditError("Списание указывает на товар другой позиции покупки.")
        meal_id = row_id(consumption, "nutrition_consumptions", "record_id")
        grams = measured_debit(serving, consumption, related(meals, meal_id, "meal_records"))
        verify_recorded_package(embedded_json(serving, "basis_json", dict), configs[position], "inventory_servings.basis_json")
        debited = debited_by_position.get(position, 0) + grams
        if debited > received:
            raise AuditError("Сумма списаний превышает приход позиции покупки.")
        debited_by_position[position] = debited
    return len(items), verify_original_purchase_links(tables, lots, configs)


def history_state(row, field):
    state = embedded_json(row, field, dict)
    if state.keys() != {"raw", "active"} or type(state["active"]) is not bool:
        raise AuditError("Для истории нужна версия с исходными полями и явной видимостью.")
    raw = state["raw"]
    if not isinstance(raw, list) or len(raw) != 11 or any(not isinstance(value, str) for value in raw):
        raise AuditError("История должна содержать исходный массив полей приёма.")
    validate_date(raw[0])
    return state


def verify_revision_links(tables, records, meals):
    revisions = index_rows(tables, "record_revisions")
    by_record = {}
    for identifier, revision in revisions.items():
        target = row_id(revision, "record_revisions", "record_id")
        related(records, target, "records")
        created = real_amount(revision, "record_revisions", "created_at")
        if created is None:
            raise AuditError("В истории отсутствует время правки.")
        before = history_state(revision, "before_json")
        after = history_state(revision, "after_json")
        by_record.setdefault(target, []).append((created, identifier, before, after))

    for target, states in by_record.items():
        states.sort(key=lambda version: version[:2])
        for previous, following in zip(states, states[1:]):
            if previous[3] != following[2]:
                raise AuditError("В экспортированной цепочке правок есть разрыв.")
        final = states[-1][3]
        record = records[target]
        if (final["raw"] != embedded_json(record, "raw_json", list) or final["active"] is not flag(record, "records", "active")
                or final["raw"][0] != record.get("observed_date") or final["raw"][0] != record.get("raw_date")):
            raise AuditError("Конечная версия расходится с текущей строкой, датой или видимостью приёма.")
        projection = meals[target].details
        if projection.get("food") != final["raw"][3].strip() or projection.get("portion") != final["raw"][4].strip():
            raise AuditError("Название или порция конечной версии расходится с проекцией приёма.")
    return len(revisions), len(by_record)


def verify_attachment_links(export, tables, targets):
    report = audit_attachments(export)
    if not report["includes_originals"]:
        raise AuditError("Выгрузка должна включать оригиналы, даже когда список вложений пуст.")
    metadata = index_rows(tables, "private_attachments", read_id=lambda row, _table, _field: attachment_id(row))
    for entry in metadata.values():
        kind = row_id(entry, "private_attachments", "target_kind")
        target = row_id(entry, "private_attachments", "target_id")
        if kind not in targets:
            raise AuditError("Вложение ссылается на неподдерживаемый тип владельца.")
        if target not in targets[kind]:
            raise AuditError("Владелец вложения отсутствует в выгрузке.")
    for original in export["attachments"]:
        entry = metadata[original["id"]]
        for field in ("name", "mime_type"):
            if row_id(original, "attachments", field) != row_id(entry, "private_attachments", field):
                raise AuditError("Имя или тип оригинала расходится с метаданными вложения.")
    return report


def audit(export):
    tables = export_tables(export)
    if any(rows != [] for name, rows in tables.items() if name not in SUPPORTED_TABLES):
        raise AuditError("В выгрузке есть непустые или повреждённые неподдерживаемые таблицы.")
    meals = {meal.identifier: meal for meal in exported_meals(tables)}
    records = index_rows(tables, "records")
    if any(row["kind"] != "meal" for row in records.values()):
        raise AuditError("В этом составе проверяются только записи питания.")
    purchases = index_rows(tables, "nutrition_purchases")
    products = index_rows(tables, "nutrition_products")
    consumptions = index_rows(tables, "nutrition_consumptions")
    stock = audit_servings(export)
    item_count, original_item_count = verify_stock_links(tables, purchases, products, consumptions, meals, stock)
    revision_count, revision_chains = verify_revision_links(tables, records, meals)
    originals = verify_attachment_links(export, tables, {
        "record": records, "product": products, "purchase": purchases, "consumption": consumptions,
    })
    return {
        "schema_version": 1, "scope": "meal_stock_revision_attachment_links",
        "meals": len(meals), "hidden_meals": sum(not meal.active for meal in meals.values()),
        "purchases": len(purchases), "purchase_items": item_count, "purchase_item_originals": original_item_count,
        "stock_servings": stock["total_servings"],
        "record_revisions": revision_count, "revision_chains": revision_chains,
        "verified_originals": originals["verified_original_count"], "verified_bytes": originals["verified_bytes"],
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description="Офлайн-проверка связей питания, покупок, ревизий и оригиналов в JSON")
    parser.add_argument("path", type=Path, help="полный переносимый JSON-экспорт проверяемого состава")
    options = parser.parse_args(argv)
    try:
        report = audit(read_export_file(options.path))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
