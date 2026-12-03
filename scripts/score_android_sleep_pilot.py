#!/usr/bin/env python3
"""Сравнить оценки Android Sleep API с референсом и границей из настроек.

Файл или stdin содержит объект dataset (synthetic или pilot) и список nights.
В каждой ночи обязательны date, time_zone, reference_start, fallback_at,
phone_status и phone_start. Начало референса может быть null. fallback_at –
готовая дата и время границы Lately. Референс и граница должны относиться к
date или предыдущей дате в указанном часовом поясе. В phone_status допустимы
successful, missing_data, not_detected, not_delivered, ambiguous. Только
successful требует начало сна, missing_data может содержать его для полноты
исходного наблюдения. При неоднозначной оценке (ambiguous) phone_start – null.
Необязательные списки meal_times и awake_intervals (пары start и end) содержат
времена RFC 3339 со смещением и точностью до микросекунды.
"""

import argparse
from dataclasses import dataclass
from datetime import date, datetime, time, timedelta, timezone
import json
import re
from statistics import median
import sys
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError


PHONE_STATUSES = ("successful", "missing_data", "not_detected", "not_delivered", "ambiguous")
EVENING_START = time(22)
MORNING_END = time(5)
DATE_PATTERN = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")
TIMESTAMP_PATTERN = re.compile(
    r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}"
    r"(?:\.[0-9]{1,6})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])"
)


@dataclass(frozen=True)
class Night:
    date: date
    reference: datetime | None
    fallback: datetime
    phone_status: str
    candidate: datetime | None
    meals: list[datetime]
    awake: list[tuple[datetime, datetime]]


def instant(value, field):
    if not isinstance(value, str) or not TIMESTAMP_PATTERN.fullmatch(value) or value.endswith("-00:00"):
        raise ValueError(f"{field}: ожидается RFC 3339 с известным смещением и точностью до микросекунды")
    try:
        return datetime.fromisoformat(value.replace("Z", "+00:00")).astimezone(timezone.utc)
    except (ValueError, OverflowError) as error:
        raise ValueError(f"{field}: недопустимые дата или время") from error


def array(value, field):
    if not isinstance(value, list):
        raise ValueError(f"{field}: ожидается список")
    return value


def observation(raw):
    if not isinstance(raw, dict):
        raise ValueError("ожидается объект")
    label = raw["date"]
    if not isinstance(label, str) or not DATE_PATTERN.fullmatch(label):
        raise ValueError("date: ожидается дата YYYY-MM-DD")
    try:
        day = date.fromisoformat(label)
        previous_day = day - timedelta(days=1)
    except (ValueError, OverflowError) as error:
        raise ValueError("date: недопустимая дата") from error
    try:
        zone = ZoneInfo(raw["time_zone"])
    except (TypeError, ValueError, ZoneInfoNotFoundError) as error:
        raise ValueError("time_zone: ожидается действительный часовой пояс IANA") from error

    status = raw["phone_status"]
    if status not in PHONE_STATUSES:
        raise ValueError("phone_status: неизвестный статус")
    phone = raw["phone_start"]
    if status == "successful" and phone is None:
        raise ValueError("phone_start: обязателен при успешной оценке")
    if status not in {"successful", "missing_data"} and phone is not None:
        raise ValueError("phone_start: должен быть null при отсутствии выбранной оценки")
    if phone is not None:
        phone = instant(phone, "phone_start")
    candidate = None
    if status == "successful":
        local = phone.astimezone(zone)
        if ((local.date() == previous_day and local.time() >= EVENING_START) or
                (local.date() == day and local.time() < MORNING_END)):
            candidate = phone

    reference = raw["reference_start"]
    if reference is not None:
        reference = instant(reference, "reference_start")
    fallback = instant(raw["fallback_at"], "fallback_at")
    night_dates = {day, previous_day}
    for field, boundary in (("reference_start", reference), ("fallback_at", fallback)):
        if boundary is not None and boundary.astimezone(zone).date() not in night_dates:
            raise ValueError(f"{field}: время относится к другой ночи в указанном часовом поясе")
    meals = [instant(value, "meal_times") for value in array(raw.get("meal_times", []), "meal_times")]
    awake = []
    for interval in array(raw.get("awake_intervals", []), "awake_intervals"):
        if not isinstance(interval, dict) or "start" not in interval or "end" not in interval:
            raise ValueError("awake_intervals: ожидаются объекты со start и end")
        start = instant(interval["start"], "awake_intervals.start")
        end = instant(interval["end"], "awake_intervals.end")
        if start >= end:
            raise ValueError("awake_intervals: конец должен быть позже начала")
        awake.append((start, end))
    return Night(day, reference, fallback, status, candidate, meals, awake)


def scores(nights, boundary):
    errors = []
    meals = meal_errors = 0
    for night in nights:
        estimate = boundary(night)
        errors.append((estimate - night.reference).total_seconds() / 60)
        meals += len(night.meals)
        meal_errors += sum((meal >= estimate) != (meal >= night.reference) for meal in night.meals)
    absolute = sorted(map(abs, errors))
    p90_rank = (90 * len(absolute) + 99) // 100
    return {
        "nights": len(errors),
        "median_absolute_minutes": median(absolute) if absolute else None,
        "p90_absolute_minutes": absolute[p90_rank - 1] if absolute else None,
        "median_signed_minutes": median(errors) if errors else None,
        "meal_count": meals,
        "meal_errors": meal_errors,
    }


def score(dataset):
    if not isinstance(dataset, dict) or dataset.get("dataset") not in ("synthetic", "pilot"):
        raise ValueError("dataset: ожидается synthetic или pilot")
    nights = []
    seen_dates = set()
    for index, raw in enumerate(array(dataset.get("nights"), "nights"), start=1):
        try:
            night = observation(raw)
            if night.date in seen_dates:
                raise ValueError("date: повтор даты")
        except KeyError as error:
            raise ValueError(f"Ночь {index}: отсутствует поле {error.args[0]}") from error
        except (ValueError, OverflowError) as error:
            raise ValueError(f"Ночь {index}: {error}") from error
        seen_dates.add(night.date)
        nights.append(night)

    reference = [night for night in nights if night.reference is not None]
    pairs = [night for night in reference if night.candidate is not None]
    awake_evidence = [night for night in nights if night.awake]
    awake_candidates = [night for night in awake_evidence if night.candidate is not None]
    status_counts = dict.fromkeys(PHONE_STATUSES, 0)
    for night in nights:
        status_counts[night.phone_status] += 1
    return {
        "synthetic": dataset["dataset"] == "synthetic",
        "nights": len(nights),
        "phone_status_counts": status_counts,
        "successful_outside_window": sum(night.phone_status == "successful" and night.candidate is None
                                         for night in nights),
        "coverage": {
            "reference_nights": len(reference),
            "paired_nights": len(pairs),
            "fraction": len(pairs) / len(reference) if reference else None,
        },
        "paired": {
            "phone": scores(pairs, lambda night: night.candidate),
            "fallback": scores(pairs, lambda night: night.fallback),
        },
        "all_reference_nights": {
            "phone_or_fallback": scores(reference, lambda night: night.candidate or night.fallback),
            "fallback": scores(reference, lambda night: night.fallback),
        },
        "awake_evidence": {
            "nights": len(awake_evidence),
            "nights_with_candidate": len(awake_candidates),
            "candidate_onsets_during_awake": sum(
                any(start <= night.candidate < end for start, end in night.awake)
                for night in awake_candidates
            ),
        },
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("input", nargs="?", default="-", help="путь к JSON или - для stdin")
    args = parser.parse_args(argv)
    try:
        if args.input == "-":
            data = json.load(sys.stdin)
        else:
            with open(args.input, encoding="utf-8") as source:
                data = json.load(source)
        report = score(data)
    except json.JSONDecodeError as error:
        print(f"Некорректный JSON, строка {error.lineno}, столбец {error.colno}", file=sys.stderr)
        return 1
    except (UnicodeError, OSError):
        print("Не удалось прочитать входные данные в UTF-8", file=sys.stderr)
        return 1
    except ValueError as error:
        print(error, file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
