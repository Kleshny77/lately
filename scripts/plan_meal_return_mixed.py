#!/usr/bin/env python3
"""Plan returning a creation, correction and deletion from one meal journal."""

import argparse
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from meal_return_journal import journal_events
from plan_meal_deletion_return import plan as plan_deletion
from plan_meal_return import plan_creation, same_json, snapshot, validate_meal_id
from plan_portion_return import plan as plan_correction, read_checkpoint


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, журналом и подтверждениями трёх операций.")
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if after_cursor != before_cursor + 3:
        raise AuditError("Между снимками должно быть ровно три события журнала.")

    creations = packet.get("creations")
    if not isinstance(creations, dict) or len(creations) != 1:
        raise AuditError("Нужно подтверждение создания одной записи.")
    created_id, creation = next(iter(creations.items()))
    validate_meal_id(created_id)
    if not isinstance(creation, dict) or creation.keys() != {"create_request", "stock_state"}:
        raise AuditError("Нужны команда создания и состояние её складского списания.")
    correction = packet.get("correction")
    if not isinstance(correction, dict) or correction.keys() != {
        "checkpoint", "destination", "correction_request", "stock_before", "stock_after",
    }:
        raise AuditError("Нужны привязка, команда и состояния списания для правки.")
    deletion = packet.get("deletion")
    if not isinstance(deletion, dict) or deletion.keys() != {
        "checkpoint", "destination", "delete_revision", "stock_before",
    }:
        raise AuditError("Нужны привязка, ревизия и состояние списания для удаления.")

    corrected_id, corrected_target, _ = read_checkpoint(correction["checkpoint"])
    deleted_id, deleted_target, _ = read_checkpoint(deletion["checkpoint"])
    if len({created_id, corrected_id, deleted_id}) != 3:
        raise AuditError("Три операции должны относиться к разным исходным записям.")
    if corrected_target == deleted_target:
        raise AuditError("Для правки и удаления нужны разные записи назначения.")
    if created_id in before or corrected_id not in before or deleted_id not in before:
        raise AuditError("В начальном снимке должны быть запись для правки и запись для удаления.")

    remaining = {created_id: "upsert", corrected_id: "upsert", deleted_id: "delete"}
    projected = before.copy()
    previous_cursor = str(before_cursor)
    commands = []
    for event in journal_events(packet.get("change_pages"), before_cursor, after_cursor):
        identifier, cursor = event["meal_id"], event["cursor"]
        if remaining.pop(identifier, None) != event["kind"]:
            raise AuditError("Журнал должен содержать одно ожидаемое событие для каждой записи.")
        if identifier == created_id:
            _, _, command = plan_creation(identifier, event["meal"], creation["create_request"], creation["stock_state"])
            projected[identifier] = event["meal"]
            operation = "create_meal"
        elif identifier == corrected_id:
            _, command = plan_correction({
                **correction,
                "before": {"cursor": previous_cursor, "meals": [before[identifier]]},
                "after": {"cursor": cursor, "meals": [event["meal"]]},
            })
            projected[identifier] = event["meal"]
            operation = "correct_portion"
        else:
            _, command = plan_deletion({
                **deletion,
                "before": {"cursor": previous_cursor, "meals": [before[identifier]]},
                "after": {"cursor": cursor, "meals": []},
                "changes": {"cursor": cursor, "has_more": False, "changes": [event]},
            })
            del projected[identifier]
            operation = "hide_meal"
        commands.append({"operation": operation, **command})
        previous_cursor = cursor

    if projected.keys() != after.keys() or any(not same_json(row, after[key]) for key, row in projected.items()):
        raise AuditError("События журнала расходятся с конечным снимком.")
    return {
        "schema_version": 1, "cursor_advance": 3, "unchanged_meals": len(before) - 2,
        "created_meals": 1, "corrected_meals": 1, "deleted_meals": 1,
    }, commands


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата создания, правки и удаления")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, журналом и подтверждениями трёх операций")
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
