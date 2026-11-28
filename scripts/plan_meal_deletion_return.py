#!/usr/bin/env python3
"""Plan returning one confirmed meal deletion as a visibility change."""

import argparse
import json
from pathlib import Path
import sys
from uuid import UUID, uuid5

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from plan_meal_return import same_json, snapshot
from plan_portion_return import read_checkpoint, verify_destination, verify_simple_meal


# UUIDv5 of urn:lately:meal-deletion-return:v1 in the standard URL namespace.
RETURN_NAMESPACE = UUID("e8ad16aa-9ec0-57fb-9d16-dba070453882")
REASON = "Возврат подтверждённого удаления записи питания"


def verify_delete_event(page, source_id, cursor):
    event = {"cursor": cursor, "meal_id": source_id, "kind": "delete"}
    if (not isinstance(page, dict) or page.get("cursor") != cursor or page.get("has_more") is not False
            or not same_json(page.get("changes"), [event])):
        raise AuditError("Журнал должен содержать единственное подтверждённое удаление исходной записи.")


def verify_deletion_source(packet, source_id):
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if after_cursor != before_cursor + 1:
        raise AuditError("Между снимками должно быть ровно одно событие журнала.")
    if source_id not in before or before.keys() - {source_id} != after.keys():
        raise AuditError("Между снимками должна исчезнуть только привязанная запись питания.")
    if any(not same_json(before[identifier], meal) for identifier, meal in after.items()):
        raise AuditError("Между снимками изменилась другая запись питания.")
    event_cursor = str(after_cursor)
    verify_delete_event(packet.get("changes"), source_id, event_cursor)
    if packet.get("stock_before") != {"status": "not_requested"}:
        raise AuditError("Нужно подтверждение отсутствия списания до удаления записи.")

    previous = before[source_id]
    protein_mg = verify_simple_meal(previous)
    accepted_revision = packet.get("delete_revision")
    if type(accepted_revision) is not int or accepted_revision != previous["revision"]:
        raise AuditError("Ревизия команды удаления расходится с исходным снимком.")
    return previous, protein_mg, event_cursor, len(after)


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, контрольной точкой и подтверждением удаления.")
    source_id, record_id, revision = read_checkpoint(packet.get("checkpoint"))
    previous, protein_mg, event_cursor, unchanged = verify_deletion_source(packet, source_id)
    verify_destination(packet.get("destination"), record_id, revision, previous, protein_mg)

    return {
        "schema_version": 1, "cursor_advance": 1, "unchanged_meals": unchanged, "deleted_meals": 1,
        "grams": previous["grams"], "protein_mg": protein_mg,
    }, {
        "body": {"record_id": record_id, "revision": revision, "active": False, "reason": REASON},
        "idempotency_key": str(uuid5(RETURN_NAMESPACE, f"{source_id}:{event_cursor}")),
    }


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата удаления одной записи питания")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, привязкой и журналом удаления")
    options = parser.parse_args()
    try:
        report, _ = plan(read_export_file(options.path))
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
