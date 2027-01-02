#!/usr/bin/env python3
"""Plan a rehearsal for simple PRIME meals using Lately's CreateMeal contract."""

import argparse
from datetime import datetime, timezone
from fractions import Fraction
from hashlib import sha256
import json
from pathlib import Path
import re
import sys
from unicodedata import category
from urllib.parse import urlsplit
from uuid import UUID

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from audit_prime_meals import AuditError, export_tables, exported_meals, read_export_file, row_id, table_rows
from meal_packaging_evidence import MASS_UNIT_DIVISORS, NUTRIENT_CODE, SOURCE_MACROS, PackagingEvidence, parse_confirmed_occurrence


MAX_GRAMS = 100_000
MAX_PROTEIN_DENSITY = 100_000
MAX_INT64 = 2**63 - 1
WHOLE_GRAMS = re.compile(r"([0-9]+)(?:[.,]0+)?\s*[gг]", re.IGNORECASE)
COMPOSITION_TIMESTAMP = re.compile(
    r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?:\.[0-9]{1,9})?(Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])"
)
COMPOSITION_FIELDS = {"id", "product_id", "source_url", "recorded_at", "nutrients"}
POINT_FIELDS = {"nutrient_code", "unit", "basis_unit", "basis_milli", "amount_milli", "source_url"}
INVALID_COMPOSITION_MAPPING = "Сопоставление составов должно быть JSON-объектом с версиями для записей из экспорта."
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
    linked = {}
    for row in table_rows(tables, table):
        identifier = row_id(row, table, "id")
        record_id = row_id(row, table, "record_id")
        if identifier in row_ids or (one_per_meal and record_id in linked):
            raise AuditError(f"В tables.{table} повторяется идентификатор или связь.")
        if record_id not in meal_ids:
            raise AuditError(f"Строка tables.{table} не связана с записью питания.")
        row_ids.add(identifier)
        linked.setdefault(record_id, []).append(row)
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
    if density > MAX_PROTEIN_DENSITY or measured_protein_mg(grams, density) != protein_mg:
        return None
    return density, protein_mg


def measured_protein_mg(grams, density):
    return (grams * density + 50) // 100


def canonical_uuid(value):
    if not isinstance(value, str) or len(value) != 36:
        return False
    try:
        identifier = UUID(value)
    except ValueError:
        return False
    return identifier.int != 0 and str(identifier) == value


def valid_composition_url(value):
    if not isinstance(value, str) or any(char.isspace() or category(char) in ("Cc", "Cs") for char in value):
        return False
    try:
        url = urlsplit(value)
        return (url.scheme in ("http", "https") and bool(url.hostname) and url.username is None
                and "\\" not in url.netloc and (url.port is None or url.port > 0))
    except ValueError:
        return False


def valid_composition_timestamp(value):
    match = COMPOSITION_TIMESTAMP.fullmatch(value) if isinstance(value, str) else None
    if match is None or match[2] == "-00:00":
        return False
    # Validate the calendar and clock without truncating the wire format to Python's microseconds.
    try:
        datetime.fromisoformat(match[1] + ("+00:00" if match[2] == "Z" else match[2]))
    except ValueError:
        return False
    return True


def composition_portion(version, grams, *, source_url=None):
    if (version is None or version.keys() != COMPOSITION_FIELDS
            or not canonical_uuid(version["id"]) or not canonical_uuid(version["product_id"])
            or not valid_composition_url(version["source_url"]) or not valid_composition_timestamp(version["recorded_at"])
            or not isinstance(version["nutrients"], list)
            or (source_url is not None and version["source_url"] != source_url)):
        return None

    amounts = {}
    for nutrient in version["nutrients"]:
        if (not isinstance(nutrient, dict) or nutrient.keys() - POINT_FIELDS
                or ("source_url" in nutrient and not valid_composition_url(nutrient["source_url"]))):
            return None
        if source_url is not None and nutrient.get("source_url", source_url) != source_url:
            return None
        code = nutrient.get("nutrient_code")
        if not isinstance(code, str) or code in amounts:
            return None
        if code not in SOURCE_MACROS and (source_url is None or NUTRIENT_CODE.fullmatch(code) is None
                or code == "carbohydrates" or code in SOURCE_MACROS.values()):
            # A plural carbohydrate code in the receiver does not contribute to CSV carbohydrates.
            return None
        basis, amount, unit = nutrient.get("basis_milli"), nutrient.get("amount_milli"), nutrient.get("unit")
        if (nutrient.get("basis_unit") != "g" or type(basis) is not int or not 1 <= basis <= MAX_INT64
                or type(amount) is not int or not 0 <= amount <= MAX_INT64 or not isinstance(unit, str)):
            return None
        if code == "protein":
            # The pinned version rounds to mg per 100 g before the meal rounds to mg per portion.
            if basis != 100_000 or unit not in ("g", "mg"):
                return None
            milli_mg = amount * 1000 if unit == "g" else amount
            if milli_mg > MAX_PROTEIN_DENSITY * 1000:
                return None
            density = (milli_mg + 500) // 1000
            portion = Fraction(measured_protein_mg(grams, density), 1000)
            if source_url is not None and Fraction(milli_mg * grams, basis * 1000) != portion:
                # The exact label cannot acquire or lose protein through the server's rounding.
                return None
            amounts[code] = portion
            continue

        divisor = (1 if unit == "kcal" else None) if code == "energy" else MASS_UNIT_DIVISORS.get(unit)
        if divisor is None:
            return None
        portion = Fraction(amount * grams, basis * divisor)
        # CSV applies six places to macros, while the calendar report allows twelve for other nutrients.
        scale = 1_000_000 if code in SOURCE_MACROS else 1_000_000_000_000
        if scale % portion.denominator:
            return None
        amounts[code] = portion
    return amounts


def meal_candidate(meal, consumed, enriched, packaging, composition_versions, confirmed_consumed_at):
    if not meal.active:
        return None, "inactive"
    if meal.day is None:
        return None, "undated"
    if meal.identifier in consumed:
        return None, "linked_consumption"
    enrichments = enriched.get(meal.identifier, ())
    bindings = packaging.for_record(meal.identifier)
    packaged = bool(bindings) or any(row.get("source_kind") == "packaging" for row in enrichments)
    if enrichments and not packaged:
        return None, "enriched_meal"
    if confirmed_consumed_at is not None and not packaged:
        return None, "unsupported_nutrients"
    grams = whole_grams(meal.details.get("portion"))
    if grams is None:
        return None, "ambiguous_mass"
    if packaged or any(meal.nutrients[name] is not None for name in ("calories", "fat_g", "carbs_g")):
        version = composition_versions.get(meal.identifier)
        consumed_at = None
        if packaged:
            if version is None or len(bindings) != 1 or len(enrichments) != 1:
                return None, "unsupported_nutrients"
            evidence = packaging.portion(meal, grams, bindings[0], enrichments[0], confirmed_consumed_at=confirmed_consumed_at)
            if evidence is None:
                return None, "unsupported_nutrients"
            source_url, expected_amounts, consumed_at = evidence
        else:
            source_url = None
            expected_amounts = {code: meal.nutrients[field] for code, field in SOURCE_MACROS.items()
                                if meal.nutrients[field] is not None}
        amounts = composition_portion(version, grams, source_url=source_url)
        if amounts != expected_amounts:
            return None, "unsupported_nutrients"
        body_field = {"composition_version_id": version["id"]}
        if consumed_at is not None:
            body_field["consumed_at"] = consumed_at
        protein = amounts.get("protein")
        protein_mg = int(protein * 1000) if protein is not None else None
    else:
        body_field = None
    name = api_name(meal.details.get("food"))
    if name is None:
        return None, "unsupported_name"
    if body_field is None:
        protein = exact_protein(grams, meal.nutrients["protein_g"])
        if protein is None:
            return None, "unrepresentable_protein"
        density, protein_mg = protein
        body_field = {"protein_mg_per_100g": density}
    try:
        source_id = meal.identifier.encode("utf-8")
    except UnicodeEncodeError:
        raise AuditError("Поле tables.records.id должно быть корректной строкой Unicode.") from None
    return {
        "body": {"name": name, "date": meal.day, "grams": grams, **body_field},
        "idempotency_key": "prime-meal-" + sha256(source_id).hexdigest(),
        "expected_protein_mg": protein_mg,
    }, None


def plan(export, *, composition_versions=None, confirmed_consumed_at=None):
    """Plan an import from a complete export and optional saved composition and time evidence."""
    tables = export_tables(export)
    meals = sorted(exported_meals(tables), key=lambda meal: meal.identifier)
    if confirmed_consumed_at is not None:
        if len(meals) != 1:
            raise AuditError("Для подтверждённого времени нужен экспорт с ровно одной записью питания.")
        confirmed_consumed_at = parse_confirmed_occurrence(confirmed_consumed_at)
        if confirmed_consumed_at > datetime.now(timezone.utc):
            raise AuditError("Подтверждённое время приёма находится в будущем.")
        table_rows(tables, "meal_time_evidence")
    meal_ids = {meal.identifier for meal in meals}
    if composition_versions is None:
        composition_versions = {}
    if (not isinstance(composition_versions, dict)
            or any(key not in meal_ids or not isinstance(version, dict) for key, version in composition_versions.items())):
        raise AuditError(INVALID_COMPOSITION_MAPPING)
    consumed = linked_records(tables, "nutrition_consumptions", meal_ids, one_per_meal=True)
    enriched = linked_records(tables, "nutrition_meal_enrichments", meal_ids)
    packaging = PackagingEvidence(tables, check_occurrence=confirmed_consumed_at is not None)

    candidates = []
    excluded = dict.fromkeys(EXCLUSION_REASONS, 0)
    days = {}
    for meal in meals:
        candidate, reason = meal_candidate(meal, consumed, enriched, packaging, composition_versions, confirmed_consumed_at)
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
    parser.add_argument("--composition-versions", type=Path, metavar="PATH",
                        help="локальный JSON-объект с ответами API о версиях состава по ID исходных записей")
    parser.add_argument("--confirmed-consumed-at", metavar="RFC3339", help="подтверждённое время единственного приёма с этикеткой")
    options = parser.parse_args()
    try:
        composition_versions = {} if options.composition_versions is None else read_export_file(options.composition_versions)
        if composition_versions is None:
            raise AuditError(INVALID_COMPOSITION_MAPPING)
        report, _ = plan(read_export_file(options.path), composition_versions=composition_versions,
                         confirmed_consumed_at=options.confirmed_consumed_at)
    except AuditError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
