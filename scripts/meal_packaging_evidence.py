"""Verify a direct, explicitly selected package label in a portable export."""

from datetime import datetime, timezone
from decimal import Decimal, InvalidOperation
from fractions import Fraction
from hashlib import sha256
from io import StringIO
import json
import re
from urllib.parse import urlsplit
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from audit_prime_meals import AuditError, MAX_SQLITE_REAL, MAX_SQLITE_REAL_SCALE, read_export, row_id, table_rows


SOURCE_MACROS = {"energy": "calories", "protein": "protein_g", "fat": "fat_g", "carbohydrate": "carbs_g"}
MASS_UNIT_DIVISORS = {"g": 1, "mg": 1000, "ug": 1_000_000}
NUTRIENT_CODE = re.compile(r"[a-z][a-z0-9_]{0,63}")
BINDING_FIELDS = {"target_revision", "identity_basis", "product_state", "preparation", "amount_unit", "amount_min", "amount_max"}
ESTIMATE_FIELDS = {"nutrient_code", "unit", "status", "value_min", "value_max", "lower_open", "upper_open",
                   "source_kind", "source_reference", "observation_id", "packaging_version_id", "packaging_revision",
                   "claim_ids", "evidence_ids", "secondary_representations", "complete"}
CLAIM_FIELDS = {"nutrient_code", "unit", "basis_unit", "basis_amount", "product_state", "preparation"}
ORIGINAL_FIELDS = CLAIM_FIELDS | {"kind", "value", "evidence_ids", "note"}
NORMALIZED_FIELDS = CLAIM_FIELDS | {"status", "lower_open", "upper_open", "value_min", "value_max"}
QUOTE_FIELDS = {"content_kind", "content_sha256", "context", "public_url", "quote", "quote_sha256",
                "side", "source_kind", "source_revision", "attachment_id"}
EVIDENCE_KEY_FIELDS = ("content_kind", "content_sha256", "quote_sha256", "side", "crop", "quote", "context", "public_url")
OCCURRENCE = re.compile(
    r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?:\.([0-9]{1,9}))?(Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])"
)
EXPLICIT_NOTE = "Время явно указано; исходная метка "
MOSCOW_NOTE_SUFFIXES = (". Часовой пояс отчётов – Москва.", ". Отчёты PRIME: Москва.")


def optional_groups(tables, table, column):
    groups = {}
    if table in tables:
        for row in table_rows(tables, table):
            groups.setdefault(row_id(row, table, column), []).append(row)
    return groups


def embedded(value, expected):
    if isinstance(value, str):
        parsed = read_export(StringIO(value))
        if isinstance(parsed, expected):
            return parsed
    raise AuditError("Некорректная структура доказательств состава упаковки.")


def source_digest(value):
    return sha256(json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode()).hexdigest()


def exact_amount(value):
    if type(value) is int and 0 <= value <= MAX_SQLITE_REAL:
        return Fraction(value)
    if (isinstance(value, Decimal) and value.is_finite() and 0 <= value <= MAX_SQLITE_REAL
            and value.as_tuple().exponent >= -MAX_SQLITE_REAL_SCALE):
        return Fraction(value)
    return None


def source_point(item, value):
    code = item.get("nutrient_code")
    if not isinstance(code, str) or NUTRIENT_CODE.fullmatch(code) is None:
        return None
    if code == "carbohydrates":
        code = "carbohydrate"
    unit = item.get("unit")
    if not isinstance(unit, str):
        return None
    if unit == "mcg":
        unit = "ug"
    divisor = (1 if unit == "kcal" else None) if code == "energy" else MASS_UNIT_DIVISORS.get(unit)
    amount = exact_amount(value)
    if divisor is None or amount is None:
        return None
    return code, amount / divisor


def closed_point(item):
    low, high = item.get("value_min"), item.get("value_max")
    if (item.get("lower_open") is not False or item.get("upper_open") is not False
            or exact_amount(high) is None or low != high):
        return None
    return source_point(item, low)


def identifier_set(items):
    if not isinstance(items, list) or not items or any(not isinstance(item, str) or not item for item in items):
        return None
    identifiers = set(items)
    return identifiers if len(identifiers) == len(items) else None


def parse_confirmed_occurrence(value):
    match = OCCURRENCE.fullmatch(value) if isinstance(value, str) else None
    if match is None or match[3] == "-00:00":
        raise AuditError("Подтверждённое время должно иметь формат RFC3339 с известным часовым поясом.")
    fraction = match[2] or ""
    if fraction[6:].strip("0"):
        raise AuditError("Подтверждённое время должно быть представимо с точностью до микросекунд.")
    offset = "+00:00" if match[3] == "Z" else match[3]
    try:
        parsed = datetime.fromisoformat(match[1] + offset)
        instant = parsed.replace(microsecond=int(fraction[:6].ljust(6, "0"))).astimezone(timezone.utc)
        if instant != datetime.min.replace(tzinfo=timezone.utc):
            return instant
    except (ValueError, OverflowError):
        pass
    raise AuditError("Подтверждённое время выходит за пределы поддерживаемых дат.")


def archived_occurrence(record, meal, raw, confirmed):
    note = raw[10]
    if meal.details.get("note") != note or not note.startswith(EXPLICIT_NOTE):
        return None
    suffix = next((suffix for suffix in MOSCOW_NOTE_SUFFIXES if note.endswith(suffix)), None)
    if suffix is None:
        return None
    original = note[len(EXPLICIT_NOTE):-len(suffix)]
    instant = parse_confirmed_occurrence(original)
    if instant != confirmed:
        return None
    try:
        moscow = instant.astimezone(ZoneInfo("Europe/Moscow"))
    except (OverflowError, ZoneInfoNotFoundError):
        return None
    clock = moscow.strftime("%H:%M")
    if (moscow.date().isoformat() != meal.day or raw[0] != meal.day or record.get("raw_date") != meal.day
            or raw[1] != clock or meal.details.get("meal_time") != clock):
        return None
    return original


def active_revision(record, meal, confirmed_consumed_at):
    # Sheets-origin portions can be deduplicated by the source report independently of their IDs.
    if record.get("source") != "native":
        return None
    raw = embedded(record.get("raw_json"), list)
    if len(raw) != 11 or any(not isinstance(cell, str) for cell in raw):
        return None
    year, month, day = meal.day.split("-")
    if (raw[0].strip() not in (meal.day, f"{day}.{month}.{year}") or raw[3].strip() != meal.details.get("food")
            or raw[4].strip() != meal.details.get("portion", "").strip()):
        return None
    consumed_at = None
    if confirmed_consumed_at is not None:
        consumed_at = archived_occurrence(record, meal, raw, confirmed_consumed_at)
        if consumed_at is None:
            return None
    else:
        projected_note = meal.details.get("note")
        if (raw[1].strip() or meal.details.get("meal_time", "") or raw[10].startswith(EXPLICIT_NOTE)
                or (isinstance(projected_note, str) and projected_note.startswith(EXPLICIT_NOTE))):
            return None
    for field, cell in zip(SOURCE_MACROS.values(), raw[5:9]):
        formatted = cell.strip().replace("\u00a0", "").replace("\u202f", "").replace(" ", "").replace(",", ".")
        point = Decimal(formatted) if formatted else None
        if (point is not None and not point.is_finite()) or point != meal.nutrients[field]:
            return None
    return source_digest([raw, True]), consumed_at


def label_claim(row, grams):
    claim = embedded(row.get("payload_json"), dict)
    if claim.keys() != {"original", "normalized"}:
        return None
    original, normalized = claim["original"], claim["normalized"]
    if (not isinstance(original, dict) or original.keys() - (ORIGINAL_FIELDS | {"rounding", "replaces_claim_id"})
            or not isinstance(normalized, dict) or normalized.keys() != NORMALIZED_FIELDS
            or original.get("kind") != "amount" or exact_amount(original.get("rounding", 0)) != 0
            or normalized["status"] != "numeric"):
        return None
    for item in (original, normalized):
        if item.get("basis_unit") != "g" or item.get("product_state") != "as_sold" or item.get("preparation") != "":
            return None
    declared = source_point(original, original.get("value"))
    saved = closed_point(normalized)
    basis = exact_amount(normalized["basis_amount"])
    if saved is None or declared != saved or not basis or exact_amount(original.get("basis_amount")) != basis:
        return None
    return saved[0], saved[1] * grams / basis, identifier_set(original.get("evidence_ids"))


def public_label_source(row):
    label = embedded(row.get("payload_json"), dict)
    source, quote, context = label.get("public_url"), label.get("quote"), label.get("context")
    if (label.keys() - QUOTE_FIELDS or label.get("content_kind") != "quote" or label.get("content_sha256") is not None
            or label.get("attachment_id") or label.get("source_kind") not in ("manufacturer", "retailer", "catalog")
            or not isinstance(quote, str) or not quote.strip() or not isinstance(context, str)
            or label.get("quote_sha256") != source_digest([quote, context]) or not isinstance(source, str)):
        return None
    url = urlsplit(source)
    if url.scheme != "https" or not url.hostname or url.username is not None or url.query or url.fragment:
        return None
    if row.get("evidence_key") != source_digest({key: label.get(key) for key in EVIDENCE_KEY_FIELDS}):
        return None
    return source


class PackagingEvidence:
    def __init__(self, tables, *, check_occurrence=False):
        self.bindings = optional_groups(tables, "packaging_bindings", "target_id")
        self.records = optional_groups(tables, "records", "id")
        self.timed = optional_groups(tables, "meal_time_evidence", "record_id")
        self.wake_assignments = optional_groups(tables, "nutrition_wake_assignments", "record_id") if check_occurrence else {}
        self.versions = optional_groups(tables, "packaging_versions", "id")
        self.claims = optional_groups(tables, "packaging_claims", "profile_version_id")
        self.evidence = optional_groups(tables, "packaging_evidence", "id")
        self.version_evidence = optional_groups(tables, "packaging_evidence", "version_id")
        self.links = optional_groups(tables, "packaging_claim_evidence", "claim_id")

    def for_record(self, identifier):
        return [row for row in self.bindings.get(identifier, ()) if row.get("target_kind") not in ("component", "purchase_item")]

    def portion(self, meal, grams, binding, enrichment, *, confirmed_consumed_at=None):
        try:
            return self._portion(meal, grams, binding, enrichment, confirmed_consumed_at)
        except (AuditError, InvalidOperation, ValueError):
            return None

    def version_revision(self, version):
        version_id = version["id"]
        # The original version hash uses native JSON float encoding, while amounts use Decimal below.
        embedded(version.get("payload_json"), dict)
        profile = dict(json.loads(version["payload_json"]), id=version_id, product_id=version["product_id"],
                       profile_version_id=version_id)
        evidence = sorted((row_id(row, "packaging_evidence", "id"), row_id(row, "packaging_evidence", "evidence_key"))
                          for row in self.version_evidence.get(version_id, ()))
        claims = []
        for row in self.claims.get(version_id, ()):
            superseded_by = row.get("superseded_by", "")
            if superseded_by is not None:
                superseded_by = row_id(row, "packaging_claims", "superseded_by")
            claims.append((row_id(row, "packaging_claims", "id"), row_id(row, "packaging_claims", "claim_key"),
                           superseded_by, row_id(row, "packaging_claims", "payload_json")))
        claims.sort(key=lambda claim: claim[0])
        links = sorted((claim_id, row_id(row, "packaging_claim_evidence", "evidence_id"))
                       for claim_id, *_ in claims for row in self.links.get(claim_id, ()))
        return source_digest([profile, evidence, claims, links])

    def _portion(self, meal, grams, binding, enrichment, confirmed_consumed_at):
        if (binding.get("target_kind") != "record" or enrichment.get("source_kind") != "packaging"
                or meal.identifier in self.timed or (confirmed_consumed_at is not None
                    and (self.timed or meal.identifier in self.wake_assignments))):
            return None
        version_id = binding.get("version_id")
        if not isinstance(version_id, str) or not version_id or version_id != enrichment.get("source_id"):
            return None
        versions = self.versions.get(version_id, ())
        if (len(versions) != 1 or versions[0].get("profile_version_id") != version_id
                or not isinstance(versions[0].get("product_id"), str) or not versions[0]["product_id"]):
            return None
        selection = embedded(binding.get("payload_json"), dict)
        if (selection.keys() != BINDING_FIELDS or selection["product_state"] != "as_sold" or selection["preparation"] != ""
                or not isinstance(selection["identity_basis"], str) or not selection["identity_basis"].strip()
                or selection["amount_unit"] != "g" or enrichment.get("portion_unit") != "g"
                or any(exact_amount(value) != grams for value in (selection["amount_min"], selection["amount_max"],
                                                                   enrichment.get("mass_min_g"), enrichment.get("mass_max_g")))):
            return None
        record = active_revision(self.records[meal.identifier][0], meal, confirmed_consumed_at)
        if record is None:
            return None
        revision, consumed_at = record
        if selection["target_revision"] != revision or enrichment.get("record_revision") != revision:
            return None

        estimates = embedded(enrichment.get("estimates_json"), list)
        active_claims = [row for row in self.claims.get(version_id, ()) if row.get("superseded_by", "") is None]
        if not estimates or len(active_claims) != len(estimates):
            return None
        claims = {row_id(row, "packaging_claims", "id"): row for row in active_claims}
        version_revision = self.version_revision(versions[0])
        amounts, sources = {}, set()
        for item in estimates:
            if (not isinstance(item, dict) or item.keys() != ESTIMATE_FIELDS or item["status"] != "label"
                    or item["complete"] is not True or item["secondary_representations"] != []
                    or item["source_kind"] != "packaging" or item["source_reference"] != version_id
                    or item["packaging_version_id"] != version_id or item["packaging_revision"] != version_revision):
                return None
            claim_ids, evidence_ids = identifier_set(item["claim_ids"]), identifier_set(item["evidence_ids"])
            point = closed_point(item)
            if claim_ids is None or len(claim_ids) != 1 or evidence_ids is None or point is None or point[0] in amounts:
                return None
            claim_id = next(iter(claim_ids))
            if item["observation_id"] != "packaging:" + source_digest([claim_id]):
                return None
            claim = claims.pop(claim_id, None)
            measured = label_claim(claim, grams) if claim is not None else None
            # Match the estimate to the live claim and its actual evidence links.
            linked = [row.get("evidence_id") for row in self.links.get(claim_id, ())]
            if measured is None or measured[:2] != point or measured[2] is None or not measured[2] <= evidence_ids:
                return None
            if identifier_set(linked) != evidence_ids:
                return None
            for evidence_id in evidence_ids:
                rows = self.evidence.get(evidence_id, ())
                if len(rows) != 1 or rows[0].get("version_id") != version_id:
                    return None
                source = public_label_source(rows[0])
                if source is None:
                    return None
                sources.add(source)
            amounts[point[0]] = point[1]

        if claims or len(sources) != 1:
            return None
        if any(amounts.get(code) != meal.nutrients[field] for code, field in SOURCE_MACROS.items()):
            return None
        return next(iter(sources)), amounts, consumed_at
