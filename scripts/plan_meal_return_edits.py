#!/usr/bin/env python3
"""Plan returning a portion correction and deletion of two different meals."""

import argparse
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from meal_return_journal import journal_events
from plan_meal_deletion_return import plan as plan_deletion
from plan_meal_return import same_json, snapshot
from plan_portion_return import plan as plan_correction, read_checkpoint


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, журналом, правкой и удалением.")
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if after_cursor != before_cursor + 2:
        raise AuditError("Между снимками должно быть ровно два события журнала.")
    correction = packet.get("correction")
    deletion = packet.get("deletion")
    if not isinstance(correction, dict) or correction.keys() != {
        "checkpoint", "destination", "correction_request", "stock_before", "stock_after",
    }:
        raise AuditError("Нужны привязка, команда и состояния списания для правки.")
    if not isinstance(deletion, dict) or deletion.keys() != {
        "checkpoint", "destination", "delete_revision", "stock_before",
    }:
        raise AuditError("Нужны привязка, ревизия и состояние списания для удаления.")
    corrected_id, corrected_destination, _ = read_checkpoint(correction["checkpoint"])
    deleted_id, deleted_destination, _ = read_checkpoint(deletion["checkpoint"])
    if corrected_id == deleted_id or corrected_destination == deleted_destination:
        raise AuditError("Правка и удаление должны относиться к разным исходным записям и разным записям назначения.")
    if corrected_id not in before or deleted_id not in before:
        raise AuditError("Обе исходные записи должны быть в начальном снимке.")

    remaining = {"upsert": corrected_id, "delete": deleted_id}
    projected = before.copy()
    frame = {"cursor": str(before_cursor), "meals": list(projected.values())}
    commands = []
    for event in journal_events(packet.get("change_pages"), before_cursor, after_cursor):
        kind = event["kind"]
        identifier = event["meal_id"]
        if remaining.get(kind) != identifier:
            raise AuditError("Журнал должен содержать одно ожидаемое событие для каждой записи.")
        del remaining[kind]
        cursor = event["cursor"]
        if kind == "upsert":
            projected[identifier] = event["meal"]
            next_frame = {"cursor": cursor, "meals": list(projected.values())}
            _, command = plan_correction({**correction, "before": frame, "after": next_frame})
            operation = "correct_portion"
        else:
            del projected[identifier]
            next_frame = {"cursor": cursor, "meals": list(projected.values())}
            one_event_page = {"cursor": cursor, "has_more": False, "changes": [event]}
            _, command = plan_deletion({**deletion, "before": frame, "after": next_frame, "changes": one_event_page})
            operation = "hide_meal"
        commands.append({"operation": operation, **command})
        frame = next_frame

    if projected.keys() != after.keys() or any(not same_json(row, after[key]) for key, row in projected.items()):
        raise AuditError("События журнала расходятся с конечным снимком.")
    return {
        "schema_version": 1, "cursor_advance": 2, "unchanged_meals": len(before) - 2,
        "corrected_meals": 1, "deleted_meals": 1,
    }, commands


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата правки и удаления двух записей питания")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, журналом и привязками записей")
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
