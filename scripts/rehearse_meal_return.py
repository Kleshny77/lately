"""Rehearse returning one timed meal with a caller-supplied test transport."""

from audit_prime_meals import AuditError
from plan_meal_return import ARCHIVE_RECIPIENT, match_create_command, plan, validate_meal_id


class RehearsalError(RuntimeError):
    """The test receiver did not confirm the planned creation."""


def apply_return(packet, post, *, recipient=ARCHIVE_RECIPIENT):
    """Return the confirmed meal from post(path, body, idempotency_key)."""
    _, command = plan(packet, recipient=recipient)
    body = command["body"]
    if "consumed_at" not in body:
        raise RehearsalError("Для этой репетиции нужен приём с точным временем.")
    try:
        reply = post("/v1/meals", body.copy(), command["idempotency_key"])
    except Exception:
        raise RehearsalError("Тестовый транспорт завершился ошибкой.") from None
    if not isinstance(reply, tuple) or len(reply) != 2 or type(reply[0]) is not int or reply[0] != 201:
        raise RehearsalError("Получатель не подтвердил создание приёма.")
    _, meal = reply
    if not isinstance(meal, dict):
        raise RehearsalError("Ответ получателя не содержит сохранённый приём.")
    try:
        identifier = meal.get("id")
        validate_meal_id(identifier)
        match_create_command(body, meal, identifier, timed=True)
    except AuditError as error:
        raise RehearsalError(f"Ответ получателя расходится с планом. {error}") from None
    return meal
