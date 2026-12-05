#!/usr/bin/env python3
"""Rehearse a restart between two synthetic receipt-to-meal imports."""

import argparse
from copy import deepcopy
from hashlib import sha256
import json
import re
import shutil
import signal
import sys
from types import SimpleNamespace
from urllib.parse import urlencode

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError
from demo import Demo, DemoError, POSTGRES_PORT, POSTGRES_USER, StopRequested, sign_in, verify_session_revoked
from demo_meal_import import SNAPSHOT, expect, verify_day
from plan_meal_return import validate_meal_id, validate_recorded_at
from plan_stock_batch_import import plan, synthetic_fixture
from plan_stock_lot import parse_timestamp


DAY = "2000-01-02"
PRODUCTS = "/v1/products"
RECEIPTS = "/v1/receipts"
LOTS = "/v1/inventory/lots"
MEALS = "/v1/meals"
COUNTER_TABLES = (
    "food_products", "food_receipts", "food_receipt_items", "inventory_lots",
    "meal_stock_debits", "meals", "meal_revisions", "meal_changes",
)
COPY_HEADER = re.compile(r"COPY public\.([a-z_]+) \((.*)\) FROM stdin;")
EXPECTED = (("41", 150_000, 121, 179_000, 4_840), ("42", 300_000, 181, 119_000, 7_240))


class OfflineDemo(Demo):
    def run_tool(self, arguments, env, log, label, timeout):
        if arguments[0] == "go":
            env = {**env, "GOPROXY": "off", "GOSUMDB": "off", "GOMAXPROCS": "2", "GOFLAGS": "-p=2"}
        super().run_tool(arguments, env, log, label, timeout)


def postgres_counts(demo, env, phase):
    log = demo.directory / f"counts-{phase}.log"
    demo.run_tool([
        "pg_dump", "--data-only", "--no-password", "--strict-names", "--format=plain",
        "--host", demo.socket_dir, "--port", str(POSTGRES_PORT), "--username", POSTGRES_USER,
        "--dbname", "postgres", *(f"--table=public.{table}" for table in COUNTER_TABLES),
    ], {**env, "PGOPTIONS": "-c default_transaction_read_only=on",
        "PGPASSFILE": str(demo.directory / "no-passfile")}, log, "Сверка PostgreSQL", 10)
    counts = {}
    table = None
    columns = 0
    for line in log.read_text(encoding="utf-8").split("\n"):
        if table is not None:
            if line == r"\.":
                table = None
            elif line.count("\t") + 1 == columns:
                counts[table] += 1
            else:
                raise AuditError("Некорректная строка COPY в снимке PostgreSQL.")
        elif line.startswith("COPY "):
            match = COPY_HEADER.fullmatch(line)
            if match is None or match[1] not in COUNTER_TABLES or match[1] in counts:
                raise AuditError("В снимке PostgreSQL неожиданный блок COPY.")
            table, header = match.groups()
            columns = len(header.split(", "))
            counts[table] = 0
    if table is not None or set(counts) != set(COUNTER_TABLES):
        raise AuditError("В снимке PostgreSQL отсутствуют ожидаемые блоки COPY.")
    return counts


def verify_counts(demo, env, phase, complete_chains):
    counts = postgres_counts(demo, env, phase)
    expected = dict.fromkeys(COUNTER_TABLES, complete_chains)
    expected["food_products"] = len(EXPECTED)
    expect(counts, expected, "Количество карточек, чеков, партий, приёмов или расходов расходится с контрольной точкой.")
    return counts


def fingerprint(value):
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return sha256(encoded).hexdigest()


def prepare_plan():
    report, chains = plan(*synthetic_fixture())
    expect(report, {"schema_version": 1, "scope": "all", "quantity_unit": "g", "planned_chains": 2,
                    "received_milli": 600_000, "debited_milli": 302_000, "remaining_milli": 298_000},
           "Агрегат плана расходится с ожидаемыми приходами и расходами.")
    expect(len(chains), len(EXPECTED), "План должен содержать две независимые цепочки.")
    for chain, (fd, package, grams, remaining, _protein) in zip(chains, EXPECTED):
        commands = chain["commands"]
        receipt = commands["receipt"]
        expect(len(receipt["items"]), 1, "В каждом тестовом чеке ожидается одна позиция.")
        item = receipt["items"][0]
        variant = item["identity"]["variant"]
        expect(item["identity"], {"variant": variant}, "Тестовая карточка должна опираться на подтверждённую фасовку.")
        expect((receipt["fiscal_identity"]["fd"], variant["package_quantity_milli"], variant["package_unit"],
                item["quantity_milli"], item["quantity_unit"], commands["meal"]["date"],
                commands["meal"]["grams"], commands["meal"]["protein_mg_per_100g"]),
               (fd, package, "g", 300_000, "g", DAY, grams, 4_000),
               "План чека расходится с контрольной фасовкой или приёмом.")
        expect(commands["debit"], {"quantity_milli": grams * 1000, "quantity_unit": "g"},
               "В плане указан другой расход.")
        expect(chain["stock"], {"schema_version": 1, "scope": "all", "quantity_unit": "g", "received_milli": 300_000,
                                "debited_milli": grams * 1000, "remaining_milli": remaining},
               "Остаток плана расходится с контрольным остатком.")
        source_id = chain["source"]["meal_id"]
        expect(commands["meal_key"], "stock-meal-" + sha256(source_id.encode("utf-8")).hexdigest(),
               "План изменил устойчивый ключ приёма.")
    first, second = [chain["commands"]["receipt"]["items"][0] for chain in chains]
    expect(first["name"], second["name"], "У двух фасовок должно быть одно название строки чека.")
    for key in ("purchase_id", "item_id", "consumption_id", "meal_id", "product_id"):
        if chains[0]["source"][key] == chains[1]["source"][key]:
            raise AuditError("Две исходные цепочки используют один и тот же идентификатор.")
    return chains


def seed_products(request, token, chains):
    products = []
    for chain in chains:
        item = chain["commands"]["receipt"]["items"][0]
        body = {"name": item["name"], "identity": item["identity"]}
        product = request("POST", PRODUCTS, 201, body, token)
        validate_meal_id(product.get("id"))
        expect(product, {**body, "id": product["id"]}, "Карточка не сохранила точную фасовку.")
        products.append(product)
    if products[0]["id"] == products[1]["id"]:
        raise AuditError("Две подтверждённые фасовки попали в одну карточку.")
    return products


def verify_products(request, token, products):
    for product in products:
        expect(request("GET", f'{PRODUCTS}/{product["id"]}', 200, token=token), product,
               "Карточка фасовки изменилась после перезапуска или повтора.")


def apply_chain(request, token, chain, product, expected_protein, *, prior=None):
    commands = chain["commands"]
    status = 201 if prior is None else 200
    submitted_receipt = commands["receipt"]
    receipt = request("POST", RECEIPTS, status, submitted_receipt, token)
    validate_meal_id(receipt.get("id"))
    validate_recorded_at(receipt.get("purchased_at"))
    if parse_timestamp(receipt["purchased_at"], "Время покупки") != parse_timestamp(submitted_receipt["purchased_at"], "Время в плане"):
        raise AuditError("Сохранённое время покупки расходится с планом.")
    expect(receipt, {**submitted_receipt, "id": receipt["id"], "purchased_at": receipt["purchased_at"],
                     "items": [{**submitted_receipt["items"][0], "product_id": product["id"]}]},
           "Строка чека не сохранила фискальный ключ, фасовку, цену или привязку к проверенной карточке.")
    expect(request("GET", f'{RECEIPTS}/{receipt["id"]}', 200, token=token), receipt,
           "Чек перед приходом должен перечитываться с той же привязкой.")
    if prior is not None:
        expect(receipt, prior["receipt"], "Повтор изменил исходный чек.")

    receipt_item = {"receipt_id": receipt["id"], "item_position": 1}
    lot = request("POST", LOTS, status, receipt_item, token)
    validate_meal_id(lot.get("id"))
    validate_recorded_at(lot.get("received_at"))
    stock = chain["stock"]
    expected_lot = {**receipt_item, "id": lot["id"], "received_at": lot["received_at"],
                    "quantity_unit": stock["quantity_unit"], "received_quantity_milli": stock["received_milli"],
                    "remaining_quantity_milli": stock["received_milli"] if prior is None else stock["remaining_milli"]}
    expect(lot, expected_lot, "Партия до записи приёма не соответствует позиции и ожидаемому остатку.")
    if prior is not None:
        expect(lot, prior["lot"], "Повтор изменил ID, остаток или время прихода партии.")

    debit = {**commands["debit"], "lot_id": lot["id"]}
    meal_body = {**commands["meal"], "stock_debit": debit}
    meal = request("POST", MEALS, 201, meal_body, token, commands["meal_key"])
    validate_meal_id(meal.get("id"))
    validate_recorded_at(meal.get("recorded_at"))
    expect(meal, {**commands["meal"], "id": meal["id"], "recorded_at": meal["recorded_at"],
                  "revision": 1, "protein_mg": expected_protein},
           "Приём расходится с датой, порцией, белком или ревизией плана.")
    result = {"product": product, "receipt": receipt, "lot": {**lot, "remaining_quantity_milli": stock["remaining_milli"]},
              "meal": meal, "debit": debit}
    if prior is not None:
        expect(result, prior, "Повтор изменил квитанцию приёма или его складскую связь.")
    return result


def verify_state(demo, env, request, token, results, phase):
    for result in results:
        receipt, lot, meal = (result[key] for key in ("receipt", "lot", "meal"))
        meal_path = f'{MEALS}/{meal["id"]}'
        for path, expected in (
            (f'{RECEIPTS}/{receipt["id"]}', receipt), (f'{LOTS}/{lot["id"]}', lot), (meal_path, meal),
            (meal_path + "/stock-debit", {"status": "completed", "debit": result["debit"]}),
        ):
            expect(request("GET", path, 200, token=token), expected, "Связь чека, партии, приёма и его расхода изменилась.")
        expect(request("GET", meal_path + "/revisions", 200, token=token, response_type=list), [meal],
               "Ожидается одна ревизия каждого импортированного приёма.")
        product = result["product"]
        grams = product["identity"]["variant"]["package_quantity_milli"] // 1000
        query = urlencode({"q": f'{product["name"]} {grams} г'})
        found = request("GET", f"{PRODUCTS}/from-purchases?{query}", 200, token=token)
        expect(found, {"status": "matched", "product_id": product["id"],
                       "candidates": [{"product": product, "receipt_name": receipt["items"][0]["name"]}]},
               "Поиск по точному размеру фасовки вернул другую карточку.")

    meals = [result["meal"] for result in results]
    cursor = str(len(meals))
    expect(request("GET", SNAPSHOT, 200, token=token), {"cursor": cursor, "meals": sorted(meals, key=lambda meal: meal["id"])},
           "Снимок содержит лишнюю запись или курсор расходится с ожидаемым.")
    expect(request("GET", "/v1/sync/changes?after=0", 200, token=token), {
        "cursor": cursor, "has_more": False, "changes": [
            {"cursor": str(index), "meal_id": meal["id"], "kind": "upsert", "meal": meal}
            for index, meal in enumerate(meals, 1)
        ],
    }, "Журнал не совпадает с порядком и количеством импортированных приёмов.")
    verify_day(request, token, DAY, len(meals), len(meals), sum(meal["protein_mg"] for meal in meals))
    name = results[0]["receipt"]["items"][0]["name"]
    query = urlencode({"name": name, "quantity_unit": "g"})
    total = sum(result["lot"]["remaining_quantity_milli"] for result in results)
    expect(request("GET", f"/v1/inventory/current?{query}", 200, token=token),
           {"status": "calculated", "name": name, "quantity_unit": "g", "min_quantity_milli": total,
            "max_quantity_milli": total, "recipe_available_milli": total}, "Итог запасов не равен сумме остатков партий.")
    for key in ("product", "receipt", "lot", "meal"):
        if len({result[key]["id"] for result in results}) != len(results):
            raise AuditError("Две цепочки объединились в одну карточку, чек, партию или приём.")
    return verify_counts(demo, env, phase, len(results))


def verify_conflicts(request, token, chains, results):
    first, second = results
    commands = chains[0]["commands"]
    wrong_receipt = deepcopy(commands["receipt"])
    wrong_receipt["items"][0]["identity"] = second["product"]["identity"]
    expect(request("POST", RECEIPTS, 409, wrong_receipt, token),
           {"code": "receipt_payload_conflict", "receipt_id": first["receipt"]["id"]},
           "Тот же фискальный ключ принял замену фасовки.")
    wrong_debit = {**commands["debit"], "lot_id": second["lot"]["id"]}
    expect(request("POST", MEALS, 409, {**commands["meal"], "stock_debit": wrong_debit}, token, commands["meal_key"]),
           {"code": "operation_id_reused"}, "Тот же ключ приёма принял расход из другой партии.")


def rehearse(demo):
    chains = prepare_plan()
    plan_sha = fingerprint(chains)
    port, binary, credential, env = demo.start_backend()
    request = demo.request_for(port)
    first_token = sign_in(request, credential, expected_account="local-development")
    products = seed_products(request, first_token, chains)
    verify_counts(demo, env, "empty", 0)
    expect(request("GET", SNAPSHOT, 200, token=first_token), {"cursor": "0", "meals": []},
           "Для репетиции нужен пустой журнал.")
    first = apply_chain(request, first_token, chains[0], products[0], EXPECTED[0][-1])
    first_counts = verify_state(demo, env, request, first_token, [first], "checkpoint")
    verify_session_revoked(request, first_token)

    port = demo.restart_backend(binary, credential, env)
    request = demo.request_for(port)
    token = sign_in(request, credential, expected_account="local-development")
    if token == first_token:
        raise DemoError("Для продолжения нужна новая сессия.")
    verify_products(request, token, products)
    verify_state(demo, env, request, token, [first], "restarted")
    retry = prepare_plan()
    expect(fingerprint(retry), plan_sha, "Повтор изменил тела команд или ключи исходного плана.")
    results = [apply_chain(request, token, chain, product, expected[-1], prior=first if index == 0 else None)
               for index, (chain, product, expected) in enumerate(zip(retry, products, EXPECTED))]
    verify_state(demo, env, request, token, results, "completed")
    for chain, result, expected in zip(retry, results, EXPECTED):
        apply_chain(request, token, chain, result["product"], expected[-1], prior=result)
    verify_conflicts(request, token, retry, results)
    counts = verify_state(demo, env, request, token, results, "replayed")
    verify_products(request, token, products)
    verify_session_revoked(request, token)

    return {
        "schema_version": 1, "scope": "synthetic_stock_batch", "status": "ok", "plan_sha256": plan_sha,
        "checkpoint": {"sync_cursor": "1", "postgres_counts": first_counts},
        "chains": [{"source": chain["source"], "fiscal_fd": expected[0], "package_milli_grams": expected[1],
                    "target_ids": {key: result[key]["id"] for key in ("product", "receipt", "lot", "meal")},
                    "item_position": result["lot"]["item_position"], "stock": chain["stock"],
                    "known_protein_mg": result["meal"]["protein_mg"]}
                   for chain, result, expected in zip(retry, results, EXPECTED)],
        "final": {"sync_cursor": "2", "postgres_counts": counts,
                  "known_protein_mg": sum(result["meal"]["protein_mg"] for result in results),
                  "remaining_quantity_milli": sum(result["lot"]["remaining_quantity_milli"] for result in results),
                  "date": DAY},
        "verified": {"backend_restart": True, "partial_state_read_before_resume": True,
                     "full_replay_preserved_receipts": True, "fiscal_and_meal_key_conflicts_rejected": True},
    }


def main():
    argparse.ArgumentParser(description="Репетиция переноса двух вымышленных чеков и связанных расходов").parse_args()
    stop = SimpleNamespace(requested=False)

    def request_stop(_signum, _frame):
        stop.requested = True

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, request_stop)
    demo = None
    report = None
    try:
        for tool in ("go", "initdb", "postgres", "pg_dump"):
            if shutil.which(tool) is None:
                raise DemoError(f"Нужен {tool} в PATH")
        demo = OfflineDemo(stop)
        report = rehearse(demo)
    except StopRequested:
        pass
    except (AuditError, DemoError, OSError, ValueError) as error:
        print(str(error).partition("\n")[0], file=sys.stderr)
    finally:
        cleaned = demo is None or demo.close()
    if stop.requested:
        print("Репетиция прервана", file=sys.stderr)
    if report is None or stop.requested or not cleaned:
        return 1
    print(json.dumps({**report, "temporary_stand_removed": True}, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
