#!/usr/bin/env python3
"""Measure validated daily protein summaries on a disposable local stand."""

import argparse
from datetime import date, timedelta
import json
import shutil
import signal
from statistics import median
import sys
from time import perf_counter_ns
from types import SimpleNamespace

if __name__ == "__main__":
    sys.dont_write_bytecode = True

from demo import Demo, DemoError, StopRequested, require_fields, sign_in


FIRST_DAY = date(2024, 1, 1)
WINDOWS = (7, 30)
WARMUP_ROUNDS = 3
MEASURED_ROUNDS = 30
MEALS_PER_DAY = 8
KNOWN_PROTEIN_MEALS_PER_DAY = 6
NANOSECONDS_PER_MILLISECOND = 1_000_000


def expected_summary(day_index):
    day = (FIRST_DAY + timedelta(days=day_index)).isoformat()
    total = 65_000 + 100 * day_index
    return {
        "date": day, "meal_count": MEALS_PER_DAY, "meals_with_protein": KNOWN_PROTEIN_MEALS_PER_DAY,
        "known_protein_mg": total, "total_protein_mg": {"min": total, "max": total},
    }


def seed_fixture(request, credential, days):
    token = sign_in(request, credential, expected_account="local-development")
    for day_index, day in enumerate(days):
        portions = (
            (100 + day_index, 10_000), (150, 12_000), (100, 8_000), (100, 12_000),
            (100, 17_000), (80, 0), (180, None), (80, None),
        )
        for meal_index, (grams, density) in enumerate(portions):
            payload = {
                "name": f"Замер питания: приём {meal_index + 1}", "date": day["date"],
                "grams": grams, "protein_mg_per_100g": density,
            }
            meal = request("POST", "/v1/meals", 201, payload, token, f"benchmark-{day_index}-{meal_index}")
            protein = None if density is None else grams * density // 100
            require_fields(meal, {**payload, "revision": 1, "protein_mg": protein},
                           "API сохранил неожиданные поля тестового приёма")
    request("DELETE", "/v1/auth/session", 204, token=token)


def measure_round(request, token, days):
    started = perf_counter_ns()
    for index, day in enumerate(days):
        response = request("GET", f"/v1/nutrition/days/{day['date']}", 200, token=token)
        require_fields(response, day, f"Неверная тестовая сводка за {day['date']}")
        require_fields(response["total_protein_mg"], day["total_protein_mg"], "Неверный тип границ белка")
        if index == 0:
            first_day_ns = perf_counter_ns() - started
    return first_day_ns, perf_counter_ns() - started


def percentiles_ms(samples):
    ordered = sorted(samples)
    # P95 is the observed sample at the one-based rank ceil(0.95 * N).
    rank = (95 * len(ordered) + 99) // 100
    return {
        "p50": median(ordered) / NANOSECONDS_PER_MILLISECOND,
        "p95": ordered[rank - 1] / NANOSECONDS_PER_MILLISECOND,
    }


def measure_window(request, credential, days):
    token = sign_in(request, credential, expected_account="local-development")
    first_day_ns, full_window_ns = measure_round(request, token, days)
    for _ in range(WARMUP_ROUNDS):
        measure_round(request, token, days)
    warm_first, warm_full = zip(*(measure_round(request, token, days) for _ in range(MEASURED_ROUNDS)))
    request("DELETE", "/v1/auth/session", 204, token=token)
    return {
        "days": len(days), "warmup_rounds": WARMUP_ROUNDS, "measured_rounds": MEASURED_ROUNDS,
        "summary_requests": len(days) * (1 + WARMUP_ROUNDS + MEASURED_ROUNDS),
        "after_restart": {
            "first_day_ms": first_day_ns / NANOSECONDS_PER_MILLISECOND,
            "full_window_ms": full_window_ns / NANOSECONDS_PER_MILLISECOND,
        },
        "warm": {"first_day_ms": percentiles_ms(warm_first), "full_window_ms": percentiles_ms(warm_full)},
    }


def benchmark(stand):
    port, binary, credential, postgres_env = stand.start_backend(wal_segment_size_mb=1)
    days = [expected_summary(index) for index in range(max(WINDOWS))]
    seed_fixture(stand.request_for(port), credential, days)
    windows = []
    for size in WINDOWS:
        port = stand.restart_backend(binary, credential, postgres_env)
        windows.append(measure_window(stand.request_for(port), credential, days[:size]))
    return {
        "status": "ok",
        "fixture": {
            "days": len(days), "meals_per_day": MEALS_PER_DAY, "meals": len(days) * MEALS_PER_DAY,
            "known_protein_meals_per_day": KNOWN_PROTEIN_MEALS_PER_DAY,
        },
        "request_order": "sequential",
        "summary_requests": sum(window["summary_requests"] for window in windows),
        "windows": windows,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description="Локальный замер дневных сводок питания Lately")
    parser.parse_args(argv)
    stop = SimpleNamespace(requested=False)

    def request_stop(_signum, _frame):
        stop.requested = True

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, request_stop)
    stand = None
    report = None
    try:
        for tool in ("go", "initdb", "postgres"):
            if shutil.which(tool) is None:
                raise DemoError(f"Нужен {tool} в PATH")
        stand = Demo(stop)
        report = benchmark(stand)
    except StopRequested:
        stop.requested = True
    except (DemoError, OSError) as error:
        print(error, file=sys.stderr)
    finally:
        if stand is not None and not stand.close():
            report = None
    if stop.requested:
        print("Замер прерван", file=sys.stderr)
    if report is None or stop.requested:
        return 1
    print(json.dumps(report), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
