#!/usr/bin/env python3
"""Measure the nutrient search started by a manual purchase in a fresh local database."""

import argparse
from collections import Counter
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from fractions import Fraction
from http.client import HTTPConnection, HTTPException
import json
import math
import os
from pathlib import Path
import re
import secrets
import signal
import statistics
import subprocess
import sys
import time
from urllib.parse import parse_qsl, quote, unquote, urlsplit, urlunsplit
from uuid import UUID

from smoke_dev import ROOT, available_port


CATALOG_SETTINGS = {
    "open_food_facts": "DAILY_OPEN_FOOD_FACTS_USER_AGENT",
    "usda_food_data_central": "DAILY_FOOD_DATA_CENTRAL_API_KEY",
}
SOURCES = ("packaging", *CATALOG_SETTINGS)
CATALOG_STATUSES = {
    "found", "not_found", "identity_mismatch", "no_supported_values", "no_additional_values", "unavailable",
}
MASS_SCALES = {"g": 1_000_000, "mg": 1_000, "ug": 1}
MAX_SAFE_INTEGER = 2**53 - 1
CODE = re.compile(r"[a-z][a-z0-9_]{0,63}")
PACKAGE_ID = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}")
DATABASE_NAME = re.compile(r"lately_nutrient_audit_[a-z0-9_]{1,40}")
USER_NAME = re.compile(r"[a-zA-Z_][a-zA-Z_0-9]{0,62}")
DATABASE_ERROR = "Set DAILY_SMOKE_DATABASE_URL to a loopback PostgreSQL URL with a lately_nutrient_audit_ database."


class AuditError(Exception):
    pass


@dataclass(frozen=True)
class AuditDatabase:
    host: str
    port: int
    database: str
    user: str
    password: str

    def connection_url(self):
        host = f"[{self.host}]" if self.host == "::1" else self.host
        auth = quote(self.user, safe="")
        if self.password:
            auth += ":" + quote(self.password, safe="")
        return f"postgresql://{auth}@{host}:{self.port}/{self.database}?sslmode=disable"

    def assert_empty(self, psql, env):
        connection = dict(env, PGHOST=self.host, PGPORT=str(self.port), PGDATABASE=self.database,
                          PGUSER=self.user, PGPASSWORD=self.password, PGSSLMODE="disable")
        stmt = ("SELECT NOT EXISTS (SELECT 1 FROM pg_catalog.pg_tables "
                "WHERE schemaname NOT IN ('pg_catalog', 'information_schema') AND left(schemaname, 3) <> 'pg_')")
        try:
            check = subprocess.run([psql, "-X", "-w", "-qAt", "-v", "ON_ERROR_STOP=1", "-c", stmt],
                                   env=connection, capture_output=True, timeout=10, check=False)
        except (OSError, subprocess.TimeoutExpired):
            raise AuditError("Could not start psql to verify the isolated audit database.") from None
        if check.returncode != 0:
            raise AuditError("Could not connect to the isolated audit database with psql.")
        if check.stdout.strip() != b"t":
            raise AuditError("The audit database already contains tables. Use a fresh database for each mode.")


def validate_database_url(raw):
    try:
        location = urlsplit(raw)
        user = unquote(location.username or "", errors="strict")
        password = unquote(location.password or "", errors="strict")
        params = parse_qsl(location.query, strict_parsing=True)
        valid = (
            location.scheme in ("postgres", "postgresql")
            and location.hostname in ("127.0.0.1", "::1") and location.port
            and not location.fragment and "\0" not in password
            and USER_NAME.fullmatch(user) and DATABASE_NAME.fullmatch(location.path.removeprefix("/"))
            and params in ([], [("sslmode", "disable")])
            and not any(ch.isspace() or ord(ch) < 32 for ch in raw)
        )
        if valid:
            return AuditDatabase(location.hostname, location.port, location.path[1:], user, password)
    except ValueError:
        pass
    raise AuditError(DATABASE_ERROR)


def isolated_environment(environ):
    return {name: value for name, value in environ.items()
            if not name.startswith(("DAILY_", "PG")) or name in CATALOG_SETTINGS.values()}


def public_url(value):
    if not isinstance(value, str) or len(value) > 2048 or any(char.isspace() or ord(char) < 32 for char in value):
        return None
    try:
        parsed = urlsplit(value)
        if parsed.scheme in ("http", "https") and parsed.hostname and parsed.username is None:
            # Provenance does not need signed query parameters or fragments.
            return urlunsplit((parsed.scheme, parsed.netloc, parsed.path, "", ""))
    except ValueError:
        pass
    return None


def safe_number(value, minimum=0):
    return type(value) is int and minimum <= value <= MAX_SAFE_INTEGER


def measure(observation, serving_mass_milli=None):
    """Return dimension, basis unit and normalized exact endpoints."""
    unit, basis_unit, basis = (observation.get(key) for key in ("unit", "basis_unit", "basis_milli"))
    if unit not in (*MASS_SCALES, "kcal", "kj") or basis_unit not in ("g", "ml", "piece", "serving") or not safe_number(basis, 1):
        return None
    point, minimum, maximum = (observation.get(key) for key in ("amount_milli", "min_milli", "max_milli"))
    if safe_number(point) and minimum is None and maximum is None:
        amounts = (point,)
    elif point is None and safe_number(minimum) and safe_number(maximum) and minimum <= maximum:
        amounts = (minimum, maximum)
    else:
        return None
    if basis_unit == "serving" and serving_mass_milli is not None:
        basis_unit = "g"
        basis = Fraction(basis * serving_mass_milli, 1000)
    dimension = "mass" if unit in MASS_SCALES else unit
    scale = MASS_SCALES.get(unit, 1)
    return dimension, basis_unit, tuple(Fraction(amount * scale) / basis for amount in amounts)


def load_fixtures(path):
    try:
        fixture = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        raise AuditError("Could not read the package fixture JSON.") from None
    rows = fixture.get("packages") if isinstance(fixture, dict) else None
    if not isinstance(rows, list) or not rows:
        raise AuditError("The fixture must have a nonempty packages array.")
    ids, gtins = set(), set()
    for index, item in enumerate(rows, 1):
        problem = AuditError(f"Package fixture row {index} does not match the audit format.")
        if not isinstance(item, dict):
            raise problem
        slug = item.get("id")
        if not isinstance(slug, str) or not PACKAGE_ID.fullmatch(slug) or slug in ids or item.get("market") not in ("RU", "US"):
            raise problem
        ids.add(slug)
        product = item.get("product")
        identity = product.get("identity") if isinstance(product, dict) else None
        gtin = identity.get("gtin") if isinstance(identity, dict) else None
        variant = identity.get("variant") if isinstance(identity, dict) else None
        if (not isinstance(gtin, str) or not re.fullmatch(r"(?:[0-9]{8}|[0-9]{12,14})", gtin)
                or gtin.lstrip("0") in gtins or not isinstance(variant, dict)
                or not safe_number(variant.get("package_quantity_milli"), 1) or variant.get("package_unit") != "g"
                or not all(isinstance(value, str) and 1 <= len(value) <= 160
                           for value in (product.get("name"), variant.get("brand"), variant.get("name")))
                or not public_url(item.get("identity_source_url"))):
            raise problem
        gtins.add(gtin.lstrip("0"))
        panels, expected = item.get("panels"), item.get("expected")
        if not isinstance(panels, list) or not 1 <= len(panels) <= 6 or not isinstance(expected, list) or not expected:
            raise problem
        if any(not isinstance(panel, dict) or panel.get("side") not in ("front", "back", "side") or not public_url(panel.get("source_url"))
               or not isinstance(panel.get("text"), str) or not 1 <= len(panel["text"]) <= 8000 for panel in panels):
            raise problem
        panel_sides = {panel["side"] for panel in panels}
        serving_mass = item.get("serving_mass_milli")
        if serving_mass is not None and not safe_number(serving_mass, 1):
            raise problem
        if any(not isinstance(value, dict) or not isinstance(value.get("nutrient_code"), str)
               or not CODE.fullmatch(value["nutrient_code"]) or not isinstance(value.get("side"), str)
               or value["side"] not in panel_sides or measure(value) is None for value in expected):
            raise problem
    return rows


class LocalAPI:
    def __init__(self, port, token=None):
        self.port = port
        self.token = token

    def request(self, path, method="GET", payload=None, operation=None, *, timeout=3):
        headers = {"Accept": "application/json"}
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        if operation:
            headers["Idempotency-Key"] = operation
        if payload is not None:
            headers["Content-Type"] = "application/json"
        # A fixed loopback client does not use proxy settings or follow redirects.
        connection = HTTPConnection("127.0.0.1", self.port, timeout=timeout)
        try:
            connection.request(method, path, body=json.dumps(payload).encode() if payload is not None else None, headers=headers)
            response = connection.getresponse()
            if response.status == 204:
                return response.status, None
            try:
                body = json.load(response)
            except ValueError:
                raise AuditError("The local server returned invalid JSON.") from None
            return response.status, body
        finally:
            connection.close()


def expect(response, status, action):
    actual, body = response
    if actual != status or not isinstance(body, dict):
        raise AuditError(f"Could not {action}. Local server returned HTTP {actual}.")
    return body


@contextmanager
def serve(database, env):
    port = available_port()
    credential = secrets.token_hex(24)
    launch_env = dict(env, DAILY_AUTH_MODE="development", DAILY_DATABASE_URL=database.connection_url(),
                      DAILY_HTTP_ADDR=f"127.0.0.1:{port}", DAILY_DEV_TOKEN=credential)
    with subprocess.Popen([ROOT / "scripts/dev.sh"], cwd=ROOT, env=launch_env, stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL, start_new_session=True) as process:
        try:
            api = LocalAPI(port)
            deadline = time.monotonic() + 120
            while time.monotonic() < deadline and process.poll() is None:
                try:
                    session = expect(api.request("/v1/auth/sessions", "POST", {"credential": credential}), 201, "create audit session")
                except (OSError, HTTPException):
                    time.sleep(0.2)
                    continue
                if session.get("account_id") != "local-development" or not session.get("access_token"):
                    raise AuditError("The local server did not return an isolated development session.")
                api.token = session["access_token"]
                break
            else:
                raise AuditError("The isolated development server did not start.")
            yield api
        finally:
            if process.poll() is None:
                try:
                    os.killpg(process.pid, signal.SIGTERM)
                    process.wait(timeout=10)
                except ProcessLookupError:
                    pass
                except subprocess.TimeoutExpired:
                    os.killpg(process.pid, signal.SIGKILL)
                    process.wait()


def canonical_id(value):
    try:
        return str(UUID(value))
    except (ValueError, TypeError, AttributeError):
        raise AuditError("The local server did not return a valid resource ID.") from None


def published_catalogs(search):
    outcomes, seen = [], set()
    values = search.get("external_results") or []
    if search.get("external_result"):
        values = [*values, search["external_result"]]
    for result in values:
        source, status = result.get("source"), result.get("status")
        if source in CATALOG_SETTINGS and source not in seen and status in CATALOG_STATUSES:
            seen.add(source)
            outcomes.append(result)
    return outcomes


def value_fields(value):
    fields = ("nutrient_code", "unit", "basis_milli", "basis_unit", "amount_milli", "min_milli", "max_milli")
    return {key: value[key] for key in fields if key in value and value[key] is not None}


def package_observations(reading):
    panels = reading["panels"]
    observations = []
    for claim in reading["claims"]:
        index = claim["panel_index"] - 1
        if not 0 <= index < len(panels):
            raise AuditError("A package observation referenced a missing panel.")
        observations.append({
            **value_fields(claim), "source": "packaging", "status": claim["status"],
            "provenance": {"side": panels[index]["side"], "source_url": public_url(panels[index]["source_url"]),
                           "quote": claim["quote"], "line_number": claim["line_number"]},
            **({"reason": claim["reason"]} if claim.get("reason") else {}),
        })
    return observations


def observations_for(search, reading):
    observations = package_observations(reading) if reading else []
    for result in published_catalogs(search):
        for value in result.get("nutrients", []):
            observations.append({
                **value_fields(value), "source": result["source"], "status": result["status"],
                "provenance": {"source_url": public_url(result.get("source_url"))},
            })
    return observations


def usable_value(observation):
    return observation["status"] in ("extracted", "found") and measure(observation) is not None


def compare_expected(expected, observations, serving_mass_milli=None):
    want = measure(expected, serving_mass_milli)
    checked = []
    for source in SOURCES:
        rows = [value for value in observations if value["source"] == source
                and value.get("nutrient_code") == expected["nutrient_code"]]
        compatible = []
        for value in rows:
            actual = measure(value, serving_mass_milli)
            if usable_value(value) and actual[:2] == want[:2] and len(actual[2]) == len(want[2]):
                compatible.append((actual[2], value))

        from_expected_panel = source != "packaging" or any(
            value["provenance"]["side"] == expected["side"] for _, value in compatible)
        unique = {value for value, _ in compatible}
        result = "missing"
        if compatible and from_expected_panel:
            result = "matched" if unique == {want[2]} else "wrong"
        entry = {"source": source, "result": result, "observations": [value for _, value in compatible] or rows}
        if len(unique) > 1:
            entry["reason"] = "conflicting_values"
        checked.append(entry)

    selected = next((entry for entry in checked if entry["result"] != "missing"), None)
    return {"expected": {**value_fields(expected), "side": expected["side"]},
            "result": selected["result"] if selected else "missing",
            "selected_source": selected["source"] if selected else None, "by_source": checked}


def no_value_reason(search, catalog_outcomes, enabled):
    if search.get("status") == "queued":
        return None
    if search.get("next_attempt_at"):
        return "retry_scheduled"
    if not enabled:
        return "catalogs_disabled"
    statuses = {result["status"] for result in catalog_outcomes}
    if "identity_mismatch" in statuses:
        return "identity_unmatched"
    if "unavailable" in statuses:
        return "catalog_unavailable"
    if statuses and statuses == {"not_found"}:
        return "catalog_not_found"
    return "no_usable_values"


def audited_product(api, item, mode, enabled, seconds, interval, *, clock=time.monotonic, sleep=time.sleep,
                    wall_clock=lambda: datetime.now(timezone.utc)):
    product = expect(api.request("/v1/products", "POST", item["product"]), 201, "save fixture product")
    product_id = canonical_id(product.get("id"))
    path = f"/v1/products/{product_id}"
    reading = None
    if mode == "packages":
        reading = expect(api.request(path + "/package-readings", "POST", {
            "identity": item["product"]["identity"], "package_revision": f"audit-{item['id']}", "panels": item["panels"],
        }, f"label-{item['id']}"), 201, "save fixture package reading")
        canonical_id(reading.get("id"))

    status, job = api.request(path + "/nutrient-search")
    if status != 404 or job != {"code": "nutrient_search_not_found"}:
        raise AuditError("An audit fixture already had a search before its first purchase.")
    purchase = {"product_id": product_id, "purchased_at": wall_clock().isoformat(),
                "quantity_milli": 1000, "quantity_unit": "piece"}
    started = clock()
    expect(api.request("/v1/inventory/lots/manual", "POST", purchase, f"buy-{item['id']}", timeout=min(seconds, 3)),
           201, "save first fixture purchase")

    serving_mass = item.get("serving_mass_milli")
    search, observations = {}, []
    comparisons = [compare_expected(value, [], serving_mass) for value in item["expected"]]
    first_value = first_matched = first_explanation = first_reason = None
    completion = "timeout"
    while (remaining := seconds - (clock() - started)) > 0:
        try:
            response = api.request(path + "/nutrient-search", timeout=min(remaining, 3))
        except TimeoutError:
            continue
        if response == (404, {"code": "nutrient_search_not_found"}):
            sleep(min(interval, max(0, seconds - (clock() - started))))
            continue
        seen_at = clock() - started
        if seen_at > seconds:
            break
        search = expect(response, 200, "read the search started by the purchase")
        if search.get("product_id") != product_id or search.get("status") not in ("queued", "found", "no_local_evidence"):
            raise AuditError("The local server returned a search for a different product or an unknown status.")
        reading_id = search.get("package_reading_id")
        if reading_id is not None and (reading is None or reading.get("id") != reading_id):
            raise AuditError("The search published an unexpected package reading.")
        if search.get("composition_version_id"):
            raise AuditError("The purchasing fixture unexpectedly had a preconfirmed composition.")
        observations = observations_for(search, reading if reading_id is not None else None)
        comparisons = [compare_expected(value, observations, serving_mass) for value in item["expected"]]
        has_value = any(usable_value(value) for value in observations)
        next_attempt = search.get("next_attempt_at")
        if has_value and first_value is None and seen_at <= seconds:
            first_value = seen_at
        if first_matched is None and any(comparison["result"] == "matched" for comparison in comparisons):
            first_matched = seen_at
        reason = no_value_reason(search, published_catalogs(search), enabled) if not has_value else ("retry_scheduled" if next_attempt else None)
        if reason and first_explanation is None and seen_at <= seconds:
            first_explanation, first_reason = seen_at, reason
        if search["status"] != "queued":
            completion = "retry_scheduled" if next_attempt else "settled"
            break
        sleep(min(interval, max(0, seconds - (clock() - started))))

    finished_after = clock() - started
    observed = [value for value in (first_value, first_explanation) if value is not None]
    outcomes = published_catalogs(search)
    catalog_statuses = {}
    for source in CATALOG_SETTINGS:
        result = next((result for result in outcomes if result["source"] == source), None)
        if result is None:
            catalog_statuses[source] = {"status": "disabled" if source not in enabled
                                        else "not_observed" if completion == "timeout" else "not_attempted"}
        else:
            catalog_statuses[source] = {"status": result["status"], "source_url": public_url(result.get("source_url"))}
    return {
        "id": item["id"], "market": item["market"], "identity_source_url": public_url(item["identity_source_url"]),
        "search_status": search.get("status", "not_observed"), "completion": completion,
        "next_attempt_at": search.get("next_attempt_at"),
        "catalog_statuses": catalog_statuses, "missing_nutrient_codes": search.get("missing_nutrient_codes", []),
        "usable_observations": sum(usable_value(value) for value in observations),
        "comparisons": comparisons,
        **({"serving_mass_milli": serving_mass} if serving_mass is not None else {}),
        "timing": {"deadline_seconds": seconds, "finished_after_seconds": round(finished_after, 3),
                   "first_matched_exact_seconds": round(first_matched, 3) if first_matched is not None else None,
                   "first_value_seconds": round(first_value, 3) if first_value is not None else None,
                   "first_explanation_seconds": round(first_explanation, 3) if first_explanation is not None else None,
                   "first_explanation": first_reason, "first_outcome_seconds": round(min(observed), 3) if observed else None,
                   "outcome_within_deadline": bool(observed)},
    }


def summarize(products):
    results, by_source, attempts = Counter(), Counter(), Counter()
    per_source = {name: Counter() for name in SOURCES}
    catalog_statuses = {name: Counter() for name in CATALOG_SETTINGS}
    for product in products:
        for source, value in product["catalog_statuses"].items():
            catalog_statuses[source][value["status"]] += 1
            if value["status"] in CATALOG_STATUSES:
                attempts[source] += 1
        for comparison in product["comparisons"]:
            results[comparison["result"]] += 1
            for source_result in comparison["by_source"]:
                per_source[source_result["source"]][source_result["result"]] += 1
            if comparison["result"] == "matched":
                by_source[comparison["selected_source"]] += 1
    latencies = [product["timing"]["first_outcome_seconds"] for product in products
                 if product["timing"]["outcome_within_deadline"]]
    first_values = [product["timing"]["first_value_seconds"] for product in products
                    if product["timing"]["first_value_seconds"] is not None]
    return {
        "products": len(products),
        "expected_values": sum(results.values()),
        **{key: results[key] for key in ("matched", "missing", "wrong")},
        "matched_exact_by_selected_source": {source: by_source[source] for source in SOURCES},
        "provider_outcomes_by_catalog": {name: attempts[name] for name in CATALOG_SETTINGS},
        "provider_statuses_by_catalog": catalog_statuses,
        "expected_results_by_source": {name: {key: counts[key] for key in ("matched", "missing", "wrong")}
                                       for name, counts in per_source.items()},
        "outcomes_within_deadline": len(latencies),
        "median_first_outcome_seconds": round(statistics.median(latencies), 3) if latencies else None,
        "median_first_value_seconds": round(statistics.median(first_values), 3) if first_values else None,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--fixtures", type=Path, required=True)
    parser.add_argument("--mode", choices=("catalogs", "packages"), required=True)
    parser.add_argument("--deadline-seconds", type=float, default=900)
    parser.add_argument("--poll-interval-seconds", type=float, default=0.25)
    parser.add_argument("--psql", default="psql")
    parser.add_argument("--output", type=Path, help="Write the JSON report to this new file instead of stdout")
    args = parser.parse_args()
    if not math.isfinite(args.deadline_seconds) or not 0 < args.deadline_seconds <= 900:
        parser.error("--deadline-seconds must be greater than 0 and at most 900")
    if not math.isfinite(args.poll_interval_seconds) or not 0.01 <= args.poll_interval_seconds <= 30:
        parser.error("--poll-interval-seconds must be between 0.01 and 30")
    try:
        database = validate_database_url(os.environ.get("DAILY_SMOKE_DATABASE_URL", ""))
        if args.output and args.output.exists():
            raise AuditError("The report destination already exists.")
        packages = load_fixtures(args.fixtures)
        env = isolated_environment(os.environ)
        env["PGPASSFILE"] = os.devnull
        database.assert_empty(args.psql, env)
        enabled = [name for name, variable in CATALOG_SETTINGS.items() if env.get(variable)]
        with serve(database, env) as api:
            products = [audited_product(api, item, args.mode, enabled, args.deadline_seconds, args.poll_interval_seconds)
                        for item in packages]
        report = {
            "mode": args.mode, "configured_catalogs": enabled,
            "measurement_endpoint": "First published non-queued search state or the audit deadline. Scheduled retries are not awaited.",
            "provider_outcome_counting": "At most one published outcome per catalog and product, not a count of HTTP calls or retries.",
            "totals": summarize(products),
            "by_market": {market: summarize([product for product in products if product["market"] == market])
                          for market in sorted({product["market"] for product in products})},
            "products": products,
        }
        if args.output:
            with args.output.open("x", encoding="utf-8") as destination:
                json.dump(report, destination, ensure_ascii=False, indent=2)
                destination.write("\n")
        else:
            print(json.dumps(report, ensure_ascii=False, indent=2))
    except AuditError as error:
        parser.exit(1, f"{error}\n")
    except (OSError, HTTPException):
        parser.exit(1, "Could not complete the isolated audit or write its report. Check the local services and output destination.\n")


if __name__ == "__main__":
    main()
