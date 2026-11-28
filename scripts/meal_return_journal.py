"""Validate saved pages of the meal history journal in cursor order."""

from audit_prime_meals import AuditError


MAX_PAGE_SIZE = 200  # GET /v1/sync/changes maximum limit.
EVENT_FIELDS = {"cursor", "kind", "meal_id"}


def journal_events(pages, before_cursor, after_cursor):
    if not isinstance(pages, list) or not pages:
        raise AuditError("Нужны все сохранённые страницы журнала.")
    cursor = before_cursor
    for index, page in enumerate(pages):
        if not isinstance(page, dict) or page.keys() != {"cursor", "has_more", "changes"}:
            raise AuditError("Нужна полная страница журнала с курсором и признаком продолжения.")
        changes = page["changes"]
        if not isinstance(changes, list) or not 1 <= len(changes) <= MAX_PAGE_SIZE:
            raise AuditError("Каждая страница журнала должна содержать от 1 до 200 событий.")
        if page["has_more"] is not (index < len(pages) - 1):
            raise AuditError("Признак продолжения журнала расходится с порядком страниц.")
        for event in changes:
            cursor += 1
            validate_event(event, cursor)
            yield event
        if page["cursor"] != str(cursor):
            raise AuditError("Курсор страницы должен совпадать с курсором её последнего события.")
    if cursor != after_cursor:
        raise AuditError("Журнал должен включать все новые события вплоть до курсора конечного снимка.")


def validate_event(event, cursor):
    if not isinstance(event, dict):
        raise AuditError("Некорректное событие журнала.")
    kind = event.get("kind")
    if kind == "upsert":
        meal = event.get("meal")
        if (event.keys() != EVENT_FIELDS | {"meal"} or not isinstance(meal, dict)
                or meal.get("id") != event["meal_id"]):
            raise AuditError("Запись события должна соответствовать его идентификатору.")
    elif kind != "delete" or event.keys() != EVENT_FIELDS:
        raise AuditError("Некорректное событие журнала.")
    if not isinstance(event["meal_id"], str) or not event["meal_id"]:
        raise AuditError("Для события журнала нужен идентификатор записи.")
    if event["cursor"] != str(cursor):
        raise AuditError("События журнала должны идти по непрерывным каноническим курсорам.")
