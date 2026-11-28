#!/usr/bin/env python3
"""Plan returning a batch of simple meals in the order of saved sync changes."""

import argparse
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from meal_return_journal import journal_events
from plan_meal_return import plan_creation, same_json, snapshot, validate_meal_id


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект со снимками, страницами журнала и командами создания.")
    before_cursor, before = snapshot(packet.get("before"))
    after_cursor, after = snapshot(packet.get("after"))
    if before.keys() - after.keys() or any(not same_json(row, after[key]) for key, row in before.items()):
        raise AuditError("Между снимками изменилась или исчезла ранее сохранённая запись.")
    new_rows = {identifier: after[identifier] for identifier in after.keys() - before.keys()}
    if not new_rows or after_cursor - before_cursor != len(new_rows):
        raise AuditError("Курсор должен продвинуться ровно на число новых записей питания.")
    creations = packet.get("creations")
    if not isinstance(creations, dict) or creations.keys() != new_rows.keys():
        raise AuditError("Нужно подтверждение создания для каждой новой записи.")

    commands = []
    grams = 0
    known_protein_meals = 0
    known_protein_mg = 0
    remaining = set(new_rows)
    for event in journal_events(packet.get("change_pages"), before_cursor, after_cursor):
        if event["kind"] != "upsert":
            raise AuditError("В пакете допустимы только события создания новых записей питания.")
        identifier = event["meal_id"]
        if identifier not in remaining:
            raise AuditError("Событие должно соответствовать новой записи и встречаться один раз.")
        if not same_json(event["meal"], new_rows[identifier]):
            raise AuditError("Запись в событии расходится с конечным снимком.")
        remaining.remove(identifier)
        validate_meal_id(identifier)
        evidence = creations[identifier]
        if not isinstance(evidence, dict) or evidence.keys() != {"create_request", "stock_state"}:
            raise AuditError("Нужна команда создания записи и её состояние списания.")
        mass, protein, command = plan_creation(
            identifier, new_rows[identifier], evidence["create_request"], evidence["stock_state"],
        )
        commands.append(command)
        grams += mass
        if protein is not None:
            known_protein_meals += 1
            known_protein_mg += protein
    return {
        "schema_version": 1, "cursor_advance": after_cursor - before_cursor, "unchanged_meals": len(before),
        "new_meals": len(new_rows), "grams": grams, "known_protein_meals": known_protein_meals,
        "known_protein_mg": known_protein_mg if known_protein_meals else None,
    }, commands


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата новых записей питания по журналу")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, страницами журнала и командами создания")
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
