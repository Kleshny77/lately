"""Apply a prepared mixed plan with a caller-supplied test transport."""

from copy import deepcopy
from math import isfinite
from uuid import UUID

from plan_portion_return import DESTINATION_REVISION


OPERATIONS = {
    "create_meal": ("/v2/records/meal", "native", {"date", "fields"}),
    "correct_portion": ("/v2/record/edit", "record_edit", {"record_id", "revision", "fields", "reason"}),
    "hide_meal": ("/v2/record/visibility", "record_visibility", {"record_id", "revision", "active", "reason"}),
}


class RehearsalError(RuntimeError):
    """The plan was invalid or execution stopped at an unconfirmed step."""


def valid_body(operation, body, body_keys):
    if not isinstance(body, dict) or body.keys() != body_keys:
        return False
    if any(not isinstance(body[key], str) or not body[key] or body[key].strip() != body[key]
           for key in body_keys - {"fields", "active"}):
        return False
    if operation != "create_meal":
        target = body["record_id"]
        if (len(target) > 200 or "\x00" in target
                or any("\ud800" <= character <= "\udfff" for character in target)
                or DESTINATION_REVISION.fullmatch(body["revision"]) is None):
            return False
    if operation == "hide_meal":
        return body["active"] is False

    fields = body["fields"]
    if not isinstance(fields, dict):
        return False
    if operation == "create_meal":
        if fields.keys() not in ({"food", "portion"}, {"food", "portion", "protein_g"}):
            return False
        if not isinstance(fields["food"], str) or not fields["food"].strip():
            return False
    elif fields.keys() != {"portion", "protein_g"}:
        return False
    protein = fields.get("protein_g")
    return isinstance(fields["portion"], str) and bool(fields["portion"].strip()) and (
        protein is None or (type(protein) is int and protein >= 0)
        or (type(protein) is float and isfinite(protein) and protein >= 0)
    )


def prepare_requests(commands):
    if not isinstance(commands, list) or len(commands) != len(OPERATIONS):
        raise RehearsalError("Нужна готовая очередь из трёх команд.")
    seen_operations = set()
    seen_keys = set()
    targets = set()
    requests = []
    for index, command in enumerate(commands, 1):
        if not isinstance(command, dict) or command.keys() != {"operation", "body", "idempotency_key"}:
            raise RehearsalError(f"Шаг {index}: неверная форма команды.")
        operation, body, key = command["operation"], command["body"], command["idempotency_key"]
        if not isinstance(operation, str) or operation not in OPERATIONS or operation in seen_operations:
            raise RehearsalError(f"Шаг {index}: неизвестная или повторная операция.")
        try:
            canonical = str(UUID(key))
        except (AttributeError, TypeError, ValueError):
            raise RehearsalError(f"Шаг {index}: некорректный ключ повтора.") from None
        if key != canonical or key in seen_keys:
            raise RehearsalError(f"Шаг {index}: некорректный или повторный ключ.")
        path, receipt_prefix, body_keys = OPERATIONS[operation]
        if not valid_body(operation, body, body_keys):
            raise RehearsalError(f"Шаг {index}: неверная форма тела команды.")
        receipt_id = f"{receipt_prefix}:{key}"
        target_id = receipt_id if operation == "create_meal" else body["record_id"]
        if target_id in targets:
            raise RehearsalError(f"Шаг {index}: команды относятся к одной записи назначения.")
        seen_operations.add(operation)
        seen_keys.add(key)
        targets.add(target_id)
        requests.append((path, deepcopy(body), key, receipt_id))
    return requests


def apply_plan(commands, post):
    """Return ordered receipts from post(path, body, idempotency_key)."""
    requests = prepare_requests(commands)
    receipts = []
    for index, (path, body, key, receipt_id) in enumerate(requests, 1):
        try:
            reply = post(path, body, key)
        except Exception:
            raise RehearsalError(f"Шаг {index}: тестовый транспорт завершился ошибкой.") from None
        if not isinstance(reply, tuple) or len(reply) != 2:
            raise RehearsalError(f"Шаг {index}: неверная форма ответа транспорта.")
        status, response = reply
        if not isinstance(status, int) or not 100 <= status <= 599:
            raise RehearsalError(f"Шаг {index}: неверный код HTTP.")
        if status != 200:
            raise RehearsalError(f"Шаг {index}: HTTP {status}.")
        if (not isinstance(response, dict) or response.keys() != {"id", "created"}
                or response["id"] != receipt_id or type(response["created"]) is not bool):
            raise RehearsalError(f"Шаг {index}: неверное подтверждение операции.")
        receipts.append({"id": response["id"], "created": response["created"]})
    return receipts
