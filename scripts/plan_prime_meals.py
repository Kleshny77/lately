#!/usr/bin/env python3
"""Plan a rehearsal for simple PRIME meals using Lately's CreateMeal contract."""

import argparse
from hashlib import sha256
import json
from pathlib import Path
import re
import sys

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, exported_meals, read_export_file, row_id, table_rows


MAX_GRAMS = 100_000
MAX_PROTEIN_DENSITY = 100_000
WHOLE_GRAMS = re.compile(r"([0-9]+)(?:[.,]0+)?\s*[gг]", re.IGNORECASE)
# Python also trims U+001C–U+001F by default. Lately uses Go's strings.TrimSpace.
GO_WHITESPACE = (
    " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005"
    "\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
)
EXCLUSION_REASONS = (
    "inactive", "undated", "linked_consumption", "enriched_meal", "ambiguous_mass",
    "unsupported_nutrients", "unsupported_name", "unrepresentable_protein",
)


def linked_records(tables, table, meal_ids, *, one_per_meal=False):
    row_ids = set()
    linked = set()
    for row in table_rows(tables, table):
        identifier = row_id(row, table, "id")
        record_id = row_id(row, table, "record_id")
        if identifier in row_ids or (one_per_meal and record_id in linked):
            raise AuditError(f"В tables.{table} повторяется идентификатор или связь.")
        if record_id not in meal_ids:
            raise AuditError(f"Строка tables.{table} не связана с записью питания.")
        row_ids.add(identifier)
        linked.add(record_id)
    return linked


def whole_grams(raw):
    match = WHOLE_GRAMS.fullmatch(raw.strip()) if isinstance(raw, str) else None
    if match is None:
        return None
    digits = match[1].lstrip("0")
    if not digits or len(digits) > len(str(MAX_GRAMS)):
        return None
    grams = int(digits)
    return grams if grams <= MAX_GRAMS else None


def api_name(raw):
    if not isinstance(raw, str):
        return None
    name = raw.strip(GO_WHITESPACE)
    if not 1 <= len(name) <= 160 or "\x00" in name or any("\ud800" <= char <= "\udfff" for char in name):
        return None
    return name


def exact_protein(grams, protein_g):
    if protein_g is None:
        return None, None
    numerator, denominator = protein_g.as_integer_ratio()
    protein_mg, submilligram = divmod(numerator * 1000, denominator)
    if submilligram:
        return None
    density, remainder = divmod(protein_mg * 100, grams)
    # On a tie the lower density is closest and compatible with Go's half-up bound.
    if remainder * 2 > grams:
        density += 1
    if density > MAX_PROTEIN_DENSITY or (grams * density + 50) // 100 != protein_mg:
        return None
    return density, protein_mg


def meal_candidate(meal, consumed, enriched):
    if not meal.active:
        return None, "inactive"
    if meal.day is None:
        return None, "undated"
    if meal.identifier in consumed:
        return None, "linked_consumption"
    if meal.identifier in enriched:
        return None, "enriched_meal"
    grams = whole_grams(meal.details.get("portion"))
    if grams is None:
        return None, "ambiguous_mass"
    if any(meal.nutrients[name] is not None for name in ("calories", "fat_g", "carbs_g")):
        return None, "unsupported_nutrients"
    name = api_name(meal.details.get("food"))
    if name is None:
        return None, "unsupported_name"
    protein = exact_protein(grams, meal.nutrients["protein_g"])
    if protein is None:
        return None, "unrepresentable_protein"
    density, protein_mg = protein
    try:
        source_id = meal.identifier.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("Поле tables.records.id должно быть корректной строкой Unicode.") from None
    return {
        "body": {"name": name, "date": meal.day, "grams": grams, "protein_mg_per_100g": density},
        "idempotency_key": "prime-meal-" + sha256(source_id).hexdigest(),
        "expected_protein_mg": protein_mg,
    }, None


def plan(export):
    """Return the aggregate report and non-public REST candidates from a parsed export."""
    tables = export_tables(export)
    meals = sorted(exported_meals(tables), key=lambda meal: meal.identifier)
    meal_ids = {meal.identifier for meal in meals}
    consumed = linked_records(tables, "nutrition_consumptions", meal_ids, one_per_meal=True)
    enriched = linked_records(tables, "nutrition_meal_enrichments", meal_ids)

    candidates = []
    excluded = dict.fromkeys(EXCLUSION_REASONS, 0)
    days = {}
    for meal in meals:
        candidate, reason = meal_candidate(meal, consumed, enriched)
        if reason is not None:
            excluded[reason] += 1
            continue
        candidates.append(candidate)
        day = days.setdefault(meal.day, {"meal_count": 0, "meals_with_protein": 0, "known_protein_mg": None})
        day["meal_count"] += 1
        protein_mg = candidate["expected_protein_mg"]
        if protein_mg is not None:
            day["meals_with_protein"] += 1
            day["known_protein_mg"] = (day["known_protein_mg"] or 0) + protein_mg

    return {
        "schema_version": 1,
        "scope": "all",
        "total_meals": len(meals),
        "candidate_meals": len(candidates),
        "excluded": excluded,
        "days": dict(sorted(days.items())),
    }, candidates


def main():
    parser = argparse.ArgumentParser(description="Спланировать репетицию переноса простых приёмов пищи из PRIME")
    parser.add_argument("path", type=Path, help="полный переносимый JSON-экспорт PRIME")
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
