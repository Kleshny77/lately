"""Rehearse returning an ordinary correction and a new stock-linked meal."""

from copy import deepcopy
from uuid import UUID

from audit_prime_meals import AuditError
from meal_return_journal import journal_events
from plan_meal_return import same_json, snapshot, validate_meal_id
from plan_portion_return import plan as plan_portion_correction, read_checkpoint
from rehearse_meal_return_mixed import OPERATIONS, RehearsalError, valid_body


def plan_correction_from_journal(before, after, change_pages, correction, linked_meal):
    """Validate both journal events before planning the ordinary correction."""
    before_cursor, before_rows = snapshot(before)
    after_cursor, after_rows = snapshot(after)
    if after_cursor != before_cursor + 2:
        raise AuditError("Между снимками должны быть ровно два события журнала.")

    if not isinstance(correction, dict) or correction.keys() != {
        "checkpoint", "destination", "correction_request", "stock_before", "stock_after",
    }:
        raise AuditError("Нужны привязка, команда правки и оба состояния списания.")
    corrected_id, _, _ = read_checkpoint(correction["checkpoint"])
    linked_id = linked_meal.get("id") if isinstance(linked_meal, dict) else None
    validate_meal_id(linked_id)
    if corrected_id not in before_rows or linked_id in before_rows or not same_json(linked_meal.get("revision"), 1):
        raise AuditError("Журнал должен продолжать обычную запись и добавлять новую связанную.")

    ordinary_event, linked_event = list(journal_events(change_pages, before_cursor, after_cursor))
    if [(event["kind"], event["meal_id"]) for event in (ordinary_event, linked_event)] != [
        ("upsert", corrected_id), ("upsert", linked_id),
    ]:
        raise AuditError("В журнале ожидаются правка порции и появление связанного приёма в этом порядке.")
    if not same_json(linked_event["meal"], linked_meal):
        raise AuditError("Связанный приём в журнале расходится с прочитанным приёмом.")

    corrected_rows = {**before_rows, corrected_id: ordinary_event["meal"]}
    if not same_json({**corrected_rows, linked_id: linked_meal}, after_rows):
        raise AuditError("События журнала расходятся с конечным снимком.")

    _, command = plan_portion_correction({
        **correction,
        "before": before,
        "after": {"cursor": ordinary_event["cursor"], "meals": list(corrected_rows.values())},
    })
    return {"operation": "correct_portion", **command}


def apply_return(command, purchase_key, debit_key, post_correction, apply_purchase, apply_debit):
    """Apply the prepared stages in order, preserving failures from the supplied transport."""
    if (not isinstance(command, dict) or command.keys() != {"operation", "body", "idempotency_key"}
            or command["operation"] != "correct_portion"):
        raise RehearsalError("Сначала нужна готовая команда правки порции.")
    path, receipt_prefix, body_keys = OPERATIONS["correct_portion"]
    if not valid_body("correct_portion", command["body"], body_keys):
        raise RehearsalError("Неверное тело команды правки порции.")

    key = command["idempotency_key"]
    keys = (key, purchase_key, debit_key)
    try:
        canonical_keys = tuple(str(UUID(value)) for value in keys)
    except (AttributeError, TypeError, ValueError):
        raise RehearsalError("Нужны три канонических ключа повтора.") from None
    if keys != canonical_keys or len(set(canonical_keys)) != len(keys):
        raise RehearsalError("Нужны три разных канонических ключа повтора.")

    reply = post_correction(path, deepcopy(command["body"]), key)
    if not isinstance(reply, tuple) or len(reply) != 2:
        raise RehearsalError("Неверная форма ответа на правку порции.")
    status, correction = reply
    if type(status) is not int or not 100 <= status <= 599:
        raise RehearsalError("Неверный код ответа на правку порции.")
    if status != 200:
        raise RehearsalError(f"Правка порции завершилась с HTTP {status}.")
    if (not isinstance(correction, dict) or correction.keys() != {"id", "created"}
            or correction["id"] != f"{receipt_prefix}:{key}" or type(correction["created"]) is not bool):
        raise RehearsalError("Получатель не подтвердил правку порции.")

    purchase = apply_purchase(purchase_key)
    debit = apply_debit(purchase, debit_key)
    return correction, purchase, debit
