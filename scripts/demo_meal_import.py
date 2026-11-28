"""Verify two attempts of a synthetic meal import through the temporary API."""

from audit_prime_meals import AuditError
from plan_meal_return import same_json, validate_meal_id, validate_recorded_at
from plan_prime_meals import plan


DAY = "2000-01-01"
NEXT_DAY = "2000-01-02"
SNAPSHOT = "/v1/sync/snapshot"
EXPECTED_MEALS = (
    {"date": DAY, "name": "Тестовый творог", "grams": 125, "protein_mg_per_100g": 12000, "protein_mg": 15000},
    {"date": DAY, "name": "Тестовый чай", "grams": 250, "protein_mg_per_100g": 0, "protein_mg": 0},
    {"date": NEXT_DAY, "name": "Тестовое яблоко", "grams": 180, "protein_mg_per_100g": None, "protein_mg": None},
)


def synthetic_export():
    samples = (
        ("entry-1", "2000-01-01", "Тестовый творог", "125 г", 15),
        ("entry-2", "2000-01-01", "Тестовый чай", "250 г", 0),
        ("entry-3", "2000-01-02", "Тестовое яблоко", "180 г", None),
        ("entry-4", "2000-01-02", "Тестовый кефир", "120 мл", None),
    )
    return {"schema_version": 1, "scope": "all", "tables": {
        "records": [
            {"id": identifier, "kind": "meal", "active": 1, "observed_date": day}
            for identifier, day, _, _, _ in samples
        ],
        "meal_records": [
            {"record_id": identifier, "food": name, "portion": portion, "protein_g": protein,
             "calories": None, "fat_g": None, "carbs_g": None}
            for identifier, _, name, portion, protein in samples
        ],
        "nutrition_consumptions": [],
        "nutrition_meal_enrichments": [],
    }}


def expect(value, expected, message):
    if not same_json(value, expected):
        raise AuditError(message)


def day_total(count, known, protein):
    return {"meal_count": count, "meals_with_protein": known, "known_protein_mg": protein}


def prepare_plan():
    report, candidates = plan(synthetic_export())
    expect(
        [report["total_meals"], report["candidate_meals"], report["excluded"]["ambiguous_mass"]],
        [4, 3, 1], "План импорта должен выбрать три записи и пропустить порцию в миллилитрах.",
    )
    expect(report["days"], {DAY: day_total(2, 2, 15000), NEXT_DAY: day_total(1, 0, None)},
           "Дневные итоги плана импорта расходятся с тестовыми значениями.")
    projection = [
        {"body": {field: value for field, value in meal.items() if field != "protein_mg"},
         "expected_protein_mg": meal["protein_mg"]}
        for meal in EXPECTED_MEALS
    ]
    expect([{field: item.get(field) for field in ("body", "expected_protein_mg")} for item in candidates],
           projection, "Команды плана расходятся с ожидаемыми датами, порциями или белком.")
    keys = [item.get("idempotency_key") for item in candidates]
    if any(not isinstance(key, str) or not key for key in keys) or len(set(keys)) != len(EXPECTED_MEALS):
        raise AuditError("План импорта должен выдать отдельный ключ для каждой записи.")
    return candidates


def create_meal(request, token, candidate, expected):
    meal = request("POST", "/v1/meals", 201, candidate["body"], token, candidate["idempotency_key"])
    validate_meal_id(meal.get("id"))
    validate_recorded_at(meal.get("recorded_at"))
    expect(meal, {**expected, "revision": 1, "id": meal["id"], "recorded_at": meal["recorded_at"]},
           "Сохранённая запись расходится с тестовыми датой, порцией, белком или первой ревизией.")
    return meal


def verify_day(request, token, day, count, known, protein):
    expected = {"date": day, **day_total(count, known, protein)}
    if protein is not None:
        expected["total_protein_mg"] = {"min": protein, "max": protein}
    expect(request("GET", f"/v1/nutrition/days/{day}", 200, token=token), expected,
           "Дневная сводка расходится с ожидаемыми значениями импорта.")


def verify_first_attempt(request, token, first_candidate):
    expect(request("GET", SNAPSHOT, 200, token=token), {"cursor": "0", "meals": []},
           "Для репетиции импорта нужен пустой демостенд.")
    first = create_meal(request, token, first_candidate, EXPECTED_MEALS[0])
    verify_partial_snapshot(request, token, first)
    verify_day(request, token, DAY, 1, 1, 15000)
    verify_day(request, token, NEXT_DAY, 0, 0, None)
    return first


def verify_partial_snapshot(request, token, first):
    expect(request("GET", SNAPSHOT, 200, token=token), {"cursor": "1", "meals": [first]},
           "Частичный снимок должен содержать ту же запись и курсор 1.")


def verify_retry(request, token, candidates, first):
    replayed = create_meal(request, token, candidates[0], EXPECTED_MEALS[0])
    expect(replayed, first, "Повтор импорта изменил ранее выданный ID или сохранённые поля.")
    meals = [replayed]
    for candidate, expected in zip(candidates[1:], EXPECTED_MEALS[1:]):
        meals.append(create_meal(request, token, candidate, expected))
    if len({meal["id"] for meal in meals}) != 3:
        raise AuditError("Импорт должен создать отдельную запись для каждой принятой порции.")
    expect(request("GET", SNAPSHOT, 200, token=token), {"cursor": "3", "meals": sorted(meals, key=lambda meal: meal["id"])},
           "Повтор импорта изменил число записей, курсор или сохранённые поля.")
    verify_day(request, token, DAY, 2, 2, 15000)
    verify_day(request, token, NEXT_DAY, 1, 0, None)
    changes = [{"cursor": str(cursor), "meal_id": meal["id"], "kind": "upsert", "meal": meal}
               for cursor, meal in enumerate(meals, 1)]
    expect(request("GET", "/v1/sync/changes?after=0", 200, token=token),
           {"cursor": "3", "changes": changes, "has_more": False},
           "Журнал должен содержать одно создание для каждой перенесённой записи.")
    return {"status": "ok", "imported_meals": 3, "skipped_meals": 1, "replayed_meals": 1,
            "day_count": 2, "sync_change_count": len(changes)}
