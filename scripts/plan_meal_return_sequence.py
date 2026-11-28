#!/usr/bin/env python3
"""Check a create, correction and deletion chain for one meal."""

import argparse
import json
from pathlib import Path
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, read_export_file
from plan_meal_deletion_return import verify_deletion_source
from plan_meal_return import plan as plan_create
from plan_portion_return import verify_correction_source


def plan(packet):
    if not isinstance(packet, dict):
        raise AuditError("Нужен JSON-объект с четырьмя снимками, командами и журналом удаления.")
    source_id = packet.get("created_meal_id")
    after_create = packet.get("after_create")
    after_correction = packet.get("after_correction")
    stock_after_create = packet.get("stock_after_create")
    stock_after_correction = packet.get("stock_after_correction")
    created, create_command = plan_create({
        "before": packet.get("before"), "after": after_create, "created_meal_id": source_id,
        "create_request": packet.get("create_request"), "stock_state": stock_after_create,
    })
    correction_packet = {
        "before": after_create, "after": after_correction, "correction_request": packet.get("correction_request"),
        "stock_before": stock_after_create, "stock_after": stock_after_correction,
    }
    verify_correction_source(correction_packet, source_id)
    deletion_packet = {
        "before": after_correction, "after": packet.get("after_delete"),
        "changes": packet.get("delete_changes"), "delete_revision": packet.get("delete_revision"),
        "stock_before": stock_after_correction,
    }
    corrected, corrected_protein, _, _ = verify_deletion_source(deletion_packet, source_id)
    return {
        "schema_version": 1, "cursor_advance": 3, "unchanged_meals": created["unchanged_meals"],
        "created_meals": 1, "corrected_meals": 1, "deleted_meals": 1,
        "created_grams": created["grams"], "corrected_grams": corrected["grams"],
        "created_protein_mg": created["protein_mg"], "corrected_protein_mg": corrected_protein,
    }, {
        "create": create_command, "correction_packet": correction_packet, "deletion_packet": deletion_packet,
    }


def main():
    parser = argparse.ArgumentParser(description="Проверить план возврата трёх событий одной записи питания")
    parser.add_argument("path", type=Path, help="JSON-файл со снимками, командами и журналом удаления")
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
