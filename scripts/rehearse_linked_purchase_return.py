"""Rehearse returning one linked purchase and measured debit on an isolated receiver."""

from datetime import timedelta
from decimal import Decimal
import re
from uuid import NAMESPACE_URL, uuid5
from zoneinfo import ZoneInfo

from audit_prime_meals import AuditError
from plan_meal_return import validate_date, validate_grams, validate_meal_id
from plan_stock_lot import FISCAL_KEY, MAX_INT64, parse_timestamp


EXPORT = "/v2/operations/export"
PURCHASES = "/v2/nutrition/purchases"
PURCHASE_DETAILS = PURCHASES + "/details"
INVENTORY = "/v2/nutrition/inventory"
CONSUME = INVENTORY + "/consume"
FISCAL_FIELDS = ("fn", "fd", "fp")
STOCK_REVISION = re.compile(r"[0-9a-f]{64}")
DEBIT_SOURCE = "Синтетическая репетиция возврата связанного приёма"
RECEIVER_TZ = ZoneInfo("Europe/Moscow")


class ReturnError(ValueError):
    pass


def _text(value):
    return isinstance(value, str) and value != "" and value == value.strip() and "\0" not in value


def _integer(value, minimum=1):
    return type(value) is int and minimum <= value <= MAX_INT64


def _json_amount(value, denominator):
    expected = Decimal(value) / denominator
    result = float(expected)
    if Decimal(str(result)) != expected:
        raise ReturnError("Величину покупки нельзя передать в JSON без потери точности.")
    return result


def _same_amount(actual, expected):
    if expected is None:
        return actual is None
    if type(actual) not in (int, float, Decimal):
        return False
    quantity = Decimal(str(actual))
    return quantity.is_finite() and quantity == Decimal(str(expected))


def _single_item(value, message):
    if not isinstance(value, list) or len(value) != 1 or not isinstance(value[0], dict):
        raise ReturnError(message)
    return value[0]


def _source_timing(receipt, meal, purchase_day, occurred_at):
    validate_date(purchase_day)
    validate_date(meal.get("date"))
    local_event = parse_timestamp(occurred_at, "Время подтверждённого приёма")
    utc_event = parse_timestamp(meal.get("consumed_at"), "Время в прочитанном приёме")
    purchased_at = parse_timestamp(receipt.get("purchased_at"), "Время покупки")
    if (utc_event.utcoffset() != timedelta(0) or utc_event != local_event
            or local_event.date().isoformat() != meal["date"]):
        raise ReturnError("Подтверждённое время или локальная дата приёма расходятся с источником.")
    # This receiver projects the meal's local clock and date in one fixed time zone.
    receiver_event = local_event.astimezone(RECEIVER_TZ)
    if receiver_event.utcoffset() != local_event.utcoffset():
        raise ReturnError("Часовой пояс получателя изменит исходное локальное время приёма.")
    if purchased_at.astimezone(RECEIVER_TZ).date().isoformat() != purchase_day or purchased_at > local_event:
        raise ReturnError("Локальная дата покупки расходится с датой чека или покупка позже приёма.")


def plan_return(chain, *, product_id, purchase_day, occurred_at):
    names = ("receipt", "lot", "meal", "debit")
    if not isinstance(chain, dict) or set(chain) != set(names) or any(not isinstance(chain[name], dict) for name in names):
        raise ReturnError("Нужны прочитанные чек, партия, приём и его прямое списание.")
    receipt, lot, meal, debit = (chain[name] for name in names)
    try:
        for entry in (receipt, lot, meal):
            validate_meal_id(entry.get("id"))
        validate_grams(meal.get("grams"))
        _source_timing(receipt, meal, purchase_day, occurred_at)
    except AuditError as error:
        raise ReturnError(str(error)) from None
    except OverflowError:
        raise ReturnError("Дата выходит за диапазон после приведения к часовому поясу получателя.") from None

    if (lot.get("receipt_id") != receipt["id"] or not _integer(lot.get("item_position"))
            or lot["item_position"] != 1 or debit.get("lot_id") != lot["id"]):
        raise ReturnError("Чек, позиция партии и списание не образуют одну цепочку.")
    line = _single_item(receipt.get("items"), "Нужна ровно одна позиция покупки.")
    received = line.get("quantity_milli")
    spent = debit.get("quantity_milli")
    remaining = lot.get("remaining_quantity_milli")
    if (any(row.get("quantity_unit") != "g" for row in (line, lot, debit))
            or not _integer(received) or not _integer(lot.get("received_quantity_milli"))
            or lot["received_quantity_milli"] != received or not _integer(spent) or spent != meal["grams"] * 1000
            or not _integer(remaining, 0) or received - spent != remaining):
        raise ReturnError("Граммовка приёма, расход и остаток партии расходятся с покупкой.")

    fiscal = receipt.get("fiscal_identity")
    if (not isinstance(fiscal, dict) or set(fiscal) != set(FISCAL_FIELDS)
            or any(not _text(fiscal[field]) for field in FISCAL_FIELDS)
            or FISCAL_KEY.fullmatch(":".join(fiscal[field] for field in FISCAL_FIELDS)) is None):
        raise ReturnError("Нужен фискальный ключ с тремя исходными строками цифр.")
    store = receipt.get("store_name", "")
    price = line.get("line_total_kopecks")
    if (not _text(line.get("name")) or (store != "" and not _text(store)) or not _text(product_id)
            or "line_total_kopecks" not in line
            or (price is not None and not _integer(price, 0))):
        raise ReturnError("Нужны корректные название позиции, магазин, цена и подтверждённый товар получателя.")

    return {
        "purchase": {
            "receipt_identity": dict(fiscal), "purchased_on": purchase_day, "store": store,
            "items": [{
                "name": line["name"], "product_id": product_id, "quantity": _json_amount(received, 1000),
                "quantity_unit": "g", "price_rub": None if price is None else _json_amount(price, 100),
            }],
        },
        "purchase_key": str(uuid5(NAMESPACE_URL, "urn:lately:linked-purchase-return:purchase:" + receipt["id"])),
        "debit_key": str(uuid5(NAMESPACE_URL, "urn:lately:linked-purchase-return:debit:" + meal["id"])),
        "occurred_at": occurred_at,
        "grams": meal["grams"],
    }


def _purchase_id(destination, purchase):
    export = destination.get(EXPORT)
    tables = export.get("tables") if isinstance(export, dict) else None
    rows = tables.get("nutrition_receipt_keys") if isinstance(tables, dict) else None
    if not isinstance(rows, list) or any(not isinstance(row, dict) or not _text(row.get("receipt_key"))
                                        or not _text(row.get("purchase_id")) for row in rows):
        raise ReturnError("Выгрузка получателя не содержит проверяемые фискальные связи.")
    key = ":".join(purchase["receipt_identity"][field] for field in FISCAL_FIELDS)
    matching = [row["purchase_id"] for row in rows if row["receipt_key"] == key]
    if len(matching) > 1:
        raise ReturnError("У получателя найдено несколько связей с одним фискальным ключом.")
    return matching[0] if matching else None


def _check_purchase(destination, purchase, purchase_id):
    details = destination.get(PURCHASE_DETAILS, purchase_id=purchase_id)
    conflict = "Чек с этим фискальным ключом расходится с исходной покупкой. Списание остановлено."
    if (not isinstance(details, dict) or details.get("id") != purchase_id
            or details.get("purchased_on") != purchase["purchased_on"] or details.get("store") != purchase["store"]):
        raise ReturnError(conflict)
    item = _single_item(details.get("items"), conflict)
    expected = purchase["items"][0]
    unit = item.get("quantity_unit")
    if (not _integer(item.get("id")) or item.get("purchase_id") != purchase_id
            or item.get("name") != expected["name"] or item.get("product_id") != expected["product_id"]
            or not isinstance(unit, str) or unit.strip().casefold() not in ("g", "г")
            or not _same_amount(item.get("quantity"), expected["quantity"])
            or "price_rub" not in item or not _same_amount(item["price_rub"], expected["price_rub"])):
        raise ReturnError(conflict)
    return item["id"]


def restore_purchase(destination, plan):
    purchase = plan["purchase"]
    purchase_id = _purchase_id(destination, purchase)
    if purchase_id is None:
        status, reply = destination.post(PURCHASES, purchase, plan["purchase_key"])
        if status != 200 or not isinstance(reply, dict) or not _text(reply.get("id")) or type(reply.get("created")) is not bool:
            raise ReturnError("Получатель не подтвердил запись покупки.")
        purchase_id = reply["id"]
        if _purchase_id(destination, purchase) != purchase_id:
            raise ReturnError("Квитанция покупки расходится с сохранённой фискальной связью.")
    return purchase_id, _check_purchase(destination, purchase, purchase_id)


def _debit_fields(plan):
    return {
        "occurred_at": plan["occurred_at"], "mode": "amount", "unit": "g",
        "amount_min": plan["grams"], "amount_max": plan["grams"], "source_text": DEBIT_SOURCE,
    }


def prepare_debit(destination, plan, purchase_id, item_id):
    if not _text(purchase_id) or not _integer(item_id):
        raise ReturnError("Для списания нужна подтверждённая позиция покупки получателя.")
    inventory = destination.get(INVENTORY, as_of=plan["occurred_at"], include_empty=True)
    items = inventory.get("items") if isinstance(inventory, dict) else None
    if not isinstance(items, list):
        raise ReturnError("Не удалось прочитать партии на исходное время приёма.")
    lot_id = f"purchase-item:{item_id}"
    matching = [row for row in items if isinstance(row, dict) and row.get("id") == lot_id]
    lot = _single_item(matching, "Не найдена единственная партия указанной позиции покупки.")
    expected = plan["purchase"]["items"][0]
    revision = lot.get("stock_revision")
    if (lot.get("purchase_id") != purchase_id or type(lot.get("purchase_item_id")) is not int
            or lot["purchase_item_id"] != item_id or lot.get("product_id") != expected["product_id"]
            or lot.get("unit") != "g" or lot.get("quantity_unknown") is not False
            or not _same_amount(lot.get("remaining_min"), expected["quantity"])
            or not _same_amount(lot.get("remaining_max"), expected["quantity"])
            or not isinstance(revision, str) or STOCK_REVISION.fullmatch(revision) is None):
        raise ReturnError("Партия, полный исходный остаток или ревизия не подтверждены. Списание остановлено.")
    return {"lot_id": lot_id, "stock_revision": revision, **_debit_fields(plan)}


def restore_debit(destination, plan, body):
    fields = _debit_fields(plan)
    if (not isinstance(body, dict) or body.keys() != fields.keys() | {"lot_id", "stock_revision"}
            or any(type(body[key]) is not type(value) or body[key] != value for key, value in fields.items())
            or not isinstance(body["stock_revision"], str) or STOCK_REVISION.fullmatch(body["stock_revision"]) is None):
        raise ReturnError("Сохранённое тело списания расходится с исходным приёмом.")
    purchase = plan["purchase"]
    purchase_id = _purchase_id(destination, purchase)
    if purchase_id is None or body["lot_id"] != f"purchase-item:{_check_purchase(destination, purchase, purchase_id)}":
        raise ReturnError("Сохранённое тело списания указывает на другую партию.")

    # A retry submits the original revision, even if the first request already changed the lot.
    status, reply = destination.post(CONSUME, body, plan["debit_key"])
    expected_id = "stock_serving:" + plan["debit_key"]
    if status != 200 or not isinstance(reply, dict) or reply.get("id") != expected_id or type(reply.get("created")) is not bool:
        raise ReturnError("Получатель не подтвердил исходное списание.")
    return expected_id, reply["created"]
