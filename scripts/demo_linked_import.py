"""Verify a meal, its stock debit and its original on a disposable stand."""

from dataclasses import replace
from hashlib import sha256
from io import StringIO
import json
import sqlite3
from urllib.parse import urlencode

from audit_prime_meals import AuditError, audit, export_tables, read_export
from demo_meal_import import SNAPSHOT, expect, verify_day
from plan_meal_return import validate_meal_id, validate_recorded_at
from plan_stock_lot import OTHER_OPERATIONS, plan
from rehearse_attachment_import import attachment_for_rehearsal, rehearse_original


DAY = "2000-01-02"
PURCHASED_AT = DAY + "T00:05:00.123456+03:00"
PURCHASED_AT_UTC = "2000-01-01T21:05:00.123456Z"
CONSUMED_AT = DAY + "T01:05:00.654321+03:00"
CONSUMED_AT_UTC = "2000-01-01T22:05:00.654321Z"
OTHER_CONSUMED_AT = DAY + "T01:05:00.654322+03:00"
SOURCE_MEAL_ID = "synthetic-linked-meal"
PRODUCT = "Тестовый творог"
MEAL = "Тестовая порция творога"
PNG_BASE64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGOIczIEAAHTANKFtlBYAAAAAElFTkSuQmCC"
PNG_SHA256 = "e4b23a2bea3f4bac555d9f5a6ca03757da4a8ef0a6dea8f6ea894571aeb17043"
PNG_SIZE = 69
STOCK = {"quantity_unit": "g", "received_milli": 500125, "debited_milli": 121000, "remaining_milli": 379125}
PROTEIN_MG = 4840
RECEIPT_PATH = "/v1/receipts"
LOT_PATH = "/v1/inventory/lots"
MEAL_PATH = "/v1/meals"
INVENTORY_PATH = "/v1/inventory/current?" + urlencode({"name": PRODUCT, "quantity_unit": "g"})


def synthetic_export():
    original = {"id": "synthetic-original", "name": "test.png", "mime_type": "image/png", "sha256": PNG_SHA256}
    tables = {name: [] for name in OTHER_OPERATIONS}
    tables.update({
        "records": [{"id": SOURCE_MEAL_ID, "kind": "meal", "observed_date": DAY, "active": 1}],
        "meal_records": [{
            "record_id": SOURCE_MEAL_ID, "food": MEAL, "portion": "121 г",
            "calories": None, "protein_g": 4.84, "fat_g": None, "carbs_g": None,
        }],
        "nutrition_purchases": [{"id": "purchase", "purchased_on": DAY, "store": "Тестовый магазин"}],
        "nutrition_purchase_items": [{
            "id": 1, "purchase_id": "purchase", "name": PRODUCT, "product_id": "product",
            "quantity_unit": "г", "quantity": 500.125, "price_rub": 153.27,
        }],
        "nutrition_receipt_keys": [{"purchase_id": "purchase", "receipt_key": "00001:02:03"}],
        "nutrition_products": [{"id": "product", "name": PRODUCT}],
        "nutrition_product_identity_history": [],
        "inventory_lot_config": [],
        "inventory_servings": [{
            "item_id": 1, "consumption_id": "consumption", "finish_lot": 0,
            "basis_json": '{"mode":"amount","unit":"g","amount_min":121,"amount_max":121}',
        }],
        "nutrition_consumptions": [{
            "id": "consumption", "record_id": SOURCE_MEAL_ID, "product_id": "product", "batch_id": None,
            "occurred_at": CONSUMED_AT,
            "identity_confirmed": 1, "portion_min": 121, "portion_max": 121, "portion_unit": "g",
            "estimates_json": '[{"nutrient_code":"protein","value_min":4.84,"value_max":4.84,"unit":"g"}]',
        }],
        "nutrition_meal_enrichments": [],
        "private_attachments": [{
            **original, "target_kind": "record", "target_id": SOURCE_MEAL_ID, "byte_count": PNG_SIZE,
        }],
    })
    return {
        "schema_version": 1, "scope": "all", "includes": {"originals": True}, "tables": tables,
        "attachments": [{**original, "base64": PNG_BASE64}],
    }


def prepare_plan():
    export = read_export(StringIO(json.dumps(synthetic_export())))
    source_summary = audit(export)
    expect([source_summary["total_meals"], source_summary["inactive_meals"], source_summary["undated"]["meal_count"]],
           [1, 0, 0], "Источник должен содержать одну активную запись питания с датой.")
    expect(source_summary["days"], {DAY: {"meal_count": 1, "nutrients": {
        "protein_g": {"known_count": 1, "sum": "4.84"},
        **{name: {"known_count": 0, "sum": None} for name in ("calories", "fat_g", "carbs_g")},
    }}}, "Дневной итог исходной записи расходится с ожидаемым.")
    stock, commands = plan(export, PURCHASED_AT, confirmed_consumed_at=CONSUMED_AT)
    expect(stock, {"schema_version": 1, "scope": "all", **STOCK}, "План не сохраняет точный остаток.")
    expect(commands["debit"], {"quantity_milli": STOCK["debited_milli"], "quantity_unit": "g"},
           "План не сохраняет точное списание.")
    expect(commands["meal"], {
        "name": MEAL, "date": DAY, "grams": 121, "protein_mg_per_100g": 4000, "consumed_at": CONSUMED_AT,
    }, "План не сохраняет исходную порцию, белок или подтверждённое время.")
    expect(commands["receipt"], {
        "fiscal_identity": {"fn": "00001", "fd": "02", "fp": "03"}, "purchased_at": PURCHASED_AT,
        "store_name": "Тестовый магазин", "items": [{
            "name": PRODUCT, "quantity_milli": 500125, "quantity_unit": "g", "line_total_kopecks": 15327,
        }],
    }, "План не сохраняет дату, массу или цену позиции чека.")
    attachment = attachment_for_rehearsal(export)
    source_meal_id = export_tables(export)["meal_records"][0]["record_id"]
    if attachment.meal_source_id != source_meal_id:
        raise AuditError("Оригинал не связан с исходным приёмом из плана.")
    expect(commands["meal_key"], "stock-meal-" + sha256(source_meal_id.encode("utf-8")).hexdigest(),
           "Ключ повтора не соответствует исходной записи.")
    expect([attachment.size, attachment.digest], [PNG_SIZE, PNG_SHA256], "Оригинал расходится с тестовым PNG.")
    return commands, attachment


def apply_chain(request, token, commands, *, prior=None):
    status = 201 if prior is None else 200
    receipt = request("POST", RECEIPT_PATH, status, commands["receipt"], token)
    validate_meal_id(receipt.get("id"))
    expect(receipt, {**commands["receipt"], "id": receipt["id"], "purchased_at": PURCHASED_AT_UTC},
           "Чек расходится с подтверждённой покупкой.")
    if prior is not None:
        expect(receipt, prior["receipt"], "Повтор чека изменил его ID или данные.")

    receive = {"receipt_id": receipt["id"], "item_position": 1}
    lot = request("POST", LOT_PATH, status, receive, token)
    validate_meal_id(lot.get("id"))
    validate_recorded_at(lot.get("received_at"))
    expected_remaining = STOCK["received_milli"] if prior is None else STOCK["remaining_milli"]
    expect(lot, {
        **receive, "id": lot["id"], "received_at": lot["received_at"], "quantity_unit": STOCK["quantity_unit"],
        "received_quantity_milli": STOCK["received_milli"], "remaining_quantity_milli": expected_remaining,
    }, "Партия или её остаток расходятся с планом.")
    if prior is not None:
        expect(lot, prior["lot"], "Повтор партии изменил ID, время поступления или остаток.")

    debit = {**commands["debit"], "lot_id": lot["id"]}
    meal_body = {**commands["meal"], "stock_debit": debit}
    meal = request("POST", MEAL_PATH, 201, meal_body, token, commands["meal_key"])
    validate_meal_id(meal.get("id"))
    validate_recorded_at(meal.get("recorded_at"))
    expect(meal, {
        **commands["meal"], "consumed_at": CONSUMED_AT_UTC,
        "id": meal["id"], "recorded_at": meal["recorded_at"], "revision": 1, "protein_mg": PROTEIN_MG,
    }, "Сохранённый приём расходится с исходными порцией, белком, датой или временем.")
    if prior is not None:
        expect(meal, prior["meal"], "Повтор приёма изменил его ID, ревизию или время создания.")
        same_instant = request("POST", MEAL_PATH, 201, {**meal_body, "consumed_at": CONSUMED_AT_UTC},
                               token, commands["meal_key"])
        expect(same_instant, prior["meal"], "То же время в UTC должно вернуть прежний приём.")
        conflict = request("POST", MEAL_PATH, 409, {**meal_body, "consumed_at": OTHER_CONSUMED_AT},
                           token, commands["meal_key"])
        expect(conflict, {"code": "operation_id_reused"}, "Изменённое время должно отклоняться с прежним ключом.")
        conflict = request("POST", MEAL_PATH, 409, {**meal_body, "grams": meal_body["grams"] + 1}, token, commands["meal_key"])
        expect(conflict, {"code": "operation_id_reused"}, "Изменённая порция должна отклоняться с прежним ключом.")

    return {"receipt": receipt, "lot": {**lot, "remaining_quantity_milli": STOCK["remaining_milli"]}, "meal": meal, "debit": debit}


def verify_destination(request, token, result):
    receipt, lot, meal = (result[field] for field in ("receipt", "lot", "meal"))
    meal_path = f"{MEAL_PATH}/{meal['id']}"
    remaining = STOCK["remaining_milli"]
    for path, expected, field in (
        (f"{RECEIPT_PATH}/{receipt['id']}", receipt, "чек"),
        (f"{LOT_PATH}/{lot['id']}", lot, "партия"),
        (meal_path, meal, "приём"),
        (meal_path + "/stock-debit", {"status": "completed", "debit": result["debit"]}, "списание"),
        (INVENTORY_PATH, {"status": "calculated", "name": PRODUCT, "quantity_unit": "g",
                          "min_quantity_milli": remaining, "max_quantity_milli": remaining,
                          "recipe_available_milli": remaining}, "остаток"),
        (SNAPSHOT, {"cursor": "1", "meals": [meal]}, "снимок"),
        ("/v1/sync/changes?after=0", {"cursor": "1", "has_more": False, "changes": [
            {"cursor": "1", "meal_id": meal["id"], "kind": "upsert", "meal": meal},
        ]}, "журнал"),
    ):
        expect(request("GET", path, 200, token=token), expected, f"Сверка связанного импорта выявила расхождение: {field}.")
    expect(request("GET", meal_path + "/revisions", 200, token=token, response_type=list), [meal],
           "У перенесённого приёма должна быть одна ревизия.")
    verify_day(request, token, DAY, 1, 1, PROTEIN_MG)
    verify_day(request, token, CONSUMED_AT_UTC[:10], 0, 0, None)


def verify_original(attachment, meal_id):
    validate_meal_id(meal_id)
    try:
        report = rehearse_original(replace(attachment, meal_source_id=meal_id))
    except (sqlite3.Error, OSError):
        raise AuditError("Не удалось проверить оригинал во временной SQLite.") from None
    expect(report, {
        "schema_version": 1, "scope": "all", "stored_files": 1, "stored_links": 1,
        "verified_bytes": PNG_SIZE, "idempotent_replay": True, "verified_after_reopen": True,
    }, "SQLite не подтвердила сохранение, связь и повторное чтение оригинала.")
    return {
        "status": "ok", "imported_meals": 1, "replayed_meals": 1, "day_count": 1, "sync_change_count": 1,
        "restart_verified": True, "known_protein_mg": PROTEIN_MG, **STOCK,
        "verified_original_count": report["stored_files"], "verified_bytes": report["verified_bytes"],
    }
