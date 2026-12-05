# Протокол демонстрации истории питания

```mermaid
flowchart LR
    iOS["iOS · SwiftUI"] --> KMP["KMP · клиент истории"]
    iOS --> Keychain["Keychain · сессия"]
    KMP --> SQLite["SQLite · история и курсор"]
    KMP -->|REST| Go["Go · API и правила питания"]
    React["Веб · React"] --> Vite["Прокси Vite"]
    Vite -->|REST| Go
    MCP["Клиент MCP"] -->|Streamable HTTP| Go
    Go --> PG["PostgreSQL · записи, ревизии, журнал"]
```

| Компонент | Что подключено |
|---|---|
| [Go и REST](../cmd/server/main.go) | [OpenAPI](../api/openapi.yaml) описывает вход, записи и синхронизацию. Go сохраняет правки и идемпотентные результаты в PostgreSQL. |
| [Общий клиент KMP](../mobile/shared/src/commonMain/kotlin/app/history/core/HistoryClient.kt) и [iOS](../mobile/ios/MealHistory/PlatformStorage.swift) | SwiftUI получает начальный снимок и последующие изменения через KMP. Keychain хранит сессию. SQLite хранит историю с курсором для того же аккаунта и сервера. Общий модуль для Android [собирается в CI](../.github/workflows/kotlin-shared.yml). |
| [React и Vite](../web/src/api.ts) | Веб открывает снимок, перечитывает отдельную запись и отправляет правку массы через REST. Сессия находится в памяти страницы. |
| [MCP](../internal/httpapi/mcp.go) | По отдельной настройке клиент читает приём по ID и правит порцию с разрешением на запись. MCP использует то же хранилище, что REST. Ключ правки действует в обоих интерфейсах. Настройки описаны в [руководстве по разработке](development.md#чтение-записи-через-локальный-mcp). |

В голосовом сценарии `POST /v1/meals` и `PATCH /v1/meals/{id}/portion` принимают подтверждённые поля и необязательный исходный `voice_transcript`. Текст создания хранится у записи, текст правки – у новой ревизии. Ответы API возвращают данные приёма. [Адаптер транскрипции](../internal/speech/transcriber.go) доступен как отдельный Go-компонент с [изолированными тестами](../internal/speech/transcriber_test.go). Демопрогон берёт готовую вымышленную расшифровку. Офлайн-проверка iOS относится к сохранённой истории.

## Прогон подтверждённой записи и правки

Из корня репозитория запустите [локальный демостенд](development.md#локальный-демостенд) командой `python3 scripts/demo.py` и оставьте его работать. Во втором терминале экспортируйте `DEMO_API` и `DEMO_KEY_FILE` со значениями из вывода стенда. Для каждого прогона возьмите свежий стенд. Пример использует отдельную вымышленную дату и Python из набора зависимостей демостенда.

```sh
python3 -E -B - <<'PY'
import json
import os
from pathlib import Path
import re
from uuid import uuid4

from scripts.demo import DemoError, MEAL_ID, demo_request, require_fields

DAY = "2000-01-01"
NAME = "Демо: йогурт с расшифровкой"
SNAPSHOT = "/v1/sync/snapshot"
CREATE_TEXT = "  Вымышленная диктовка: сто двадцать пять граммов йогурта.\n"
EDIT_TEXT = " Вымышленное уточнение: на самом деле сто десять граммов. "


def check(condition, message):
    if not condition:
        raise DemoError(message)


def equal(value, expected, message):
    check(json.dumps(value, sort_keys=True) == json.dumps(expected, sort_keys=True), message)


def run():
    match = re.fullmatch(r"http://127\.0\.0\.1:([1-9][0-9]{0,4})", os.environ.get("DEMO_API", ""))
    check(match is not None and int(match[1]) <= 65535, "Укажите адрес API временного демостенда")
    key_file = Path(os.environ.get("DEMO_KEY_FILE", "")).resolve()
    check(key_file.name == "token" and key_file.parent.name.startswith("lately-demo-")
          and key_file.parent.parent == Path("/tmp").resolve(), "Укажите файл ключа временного демостенда")
    try:
        credential = key_file.read_text(encoding="ascii").strip()
    except (OSError, UnicodeError):
        raise DemoError("Не удалось прочитать ключ демостенда") from None

    token = None

    def request(method, path, status, payload=None, *, operation=None, response_type=dict):
        reply = demo_request(int(match[1]), method, path, status, payload, token, operation, response_type=response_type)
        wire = json.dumps(reply, ensure_ascii=False)
        check('"voice_transcript"' not in wire and all(
            text.strip() not in wire for text in (CREATE_TEXT, EDIT_TEXT)
        ), "Ответ API содержит исходную расшифровку")
        return reply

    session = request("POST", "/v1/auth/sessions", 201, {"credential": credential})
    token = session.get("access_token")
    check(isinstance(token, str) and bool(token), "Демостенд не вернул токен сессии")
    try:
        require_fields(session, {"account_id": "local-development"}, "Ожидался тестовый аккаунт")
        baseline = request("GET", SNAPSHOT, 200)
        require_fields(baseline, {"cursor": "4"}, "Ожидался свежий демостенд")
        baseline_meals = baseline.get("meals")
        check(isinstance(baseline_meals, list) and len(baseline_meals) == 3
              and all(isinstance(meal, dict) and isinstance(meal.get("name"), str) for meal in baseline_meals)
              and {meal["name"] for meal in baseline_meals} == {"Демо: йогурт", "Демо: яблоко", "Демо: творог"},
              "Начальная история расходится с тестовой загрузкой")
        cursor = int(baseline["cursor"])
        day_path = f"/v1/nutrition/days/{DAY}"
        require_fields(request("GET", day_path, 200), {
            "date": DAY, "meal_count": 0, "meals_with_protein": 0, "known_protein_mg": None,
        }, "Дата прогона должна быть свободна")

        create_key, edit_key = str(uuid4()), str(uuid4())
        create = {"name": NAME, "date": DAY, "grams": 125, "protein_mg_per_100g": 12000,
                  "voice_transcript": CREATE_TEXT}
        created = request("POST", "/v1/meals", 201, create, operation=create_key)
        require_fields(created, {"name": NAME, "date": DAY, "grams": 125, "revision": 1,
                                 "protein_mg_per_100g": 12000, "protein_mg": 15000}, "Неверный результат создания")
        meal_id, recorded_at = created.get("id"), created.get("recorded_at")
        check(isinstance(meal_id, str) and MEAL_ID.fullmatch(meal_id)
              and isinstance(recorded_at, str) and bool(recorded_at), "Нет ID или времени создания")

        meal_path = f"/v1/meals/{meal_id}"
        edit = {"grams": 110, "revision": 1, "voice_transcript": EDIT_TEXT}
        corrected = request("PATCH", meal_path + "/portion", 200, edit, operation=edit_key)
        equal(corrected, {**created, "grams": 110, "protein_mg": 13200, "revision": 2},
              "Правка изменила лишние поля или неверно пересчитала порцию")
        equal(request("POST", "/v1/meals", 201, create, operation=create_key), created, "Повтор создания изменил ответ")
        equal(request("PATCH", meal_path + "/portion", 200, edit, operation=edit_key), corrected, "Повтор правки изменил ответ")
        equal(request("GET", meal_path, 200), corrected, "Текущая запись расходится с правкой")
        equal(request("GET", meal_path + "/revisions", 200, response_type=list), [created, corrected],
              "Ожидались две исходные ревизии")

        summary = request("GET", day_path, 200)
        require_fields(summary, {
            "date": DAY, "meal_count": 1, "meals_with_protein": 1, "known_protein_mg": 13200,
        }, "Дневная сводка расходится с исправленной порцией")
        equal(summary.get("total_protein_mg"), {"min": 13200, "max": 13200}, "Неверный итог белка")
        final_cursor = str(cursor + 2)
        after = request("GET", SNAPSHOT, 200)
        require_fields(after, {"cursor": final_cursor}, "Ожидалось ровно два события синхронизации")
        meals = after.get("meals")
        check(isinstance(meals, list) and len(meals) == 4, "Ожидалась одна новая запись")
        matches = [meal for meal in meals if isinstance(meal, dict) and meal.get("id") == meal_id]
        equal(matches, [corrected], "Снимок расходится с исправленной записью")
        equal(request("GET", f"/v1/sync/changes?after={cursor}", 200), {
            "cursor": final_cursor, "has_more": False,
            "changes": [
                {"cursor": str(cursor + 1), "kind": "upsert", "meal_id": meal_id, "meal": created},
                {"cursor": final_cursor, "kind": "upsert", "meal_id": meal_id, "meal": corrected},
            ],
        }, "Журнал расходится с двумя подтверждёнными действиями")
    finally:
        request("DELETE", "/v1/auth/session", 204)
        request("GET", SNAPSHOT, 401)
    print(json.dumps({"status": "ok", "grams": 110, "protein_mg": 13200, "revision_count": 2, "sync_change_count": 2}))


try:
    run()
except DemoError as error:
    raise SystemExit(str(error)) from None
PY
```

После прогона остановите демостенд в первом терминале нажатием `Ctrl+C`.

## Как проверять остальные части

- `python3 scripts/demo.py --check` сверяет вход, три записи, ревизии и две дневные сводки на временном Go и PostgreSQL. `python3 scripts/demo.py --web --check` дополнительно проверяет HTML и чтение с правкой через Vite. Подготовка зависимостей описана в [руководстве по разработке](development.md#веб-на-демостенде).
- [Двухэтапный XCUITest](development.md#проверка-сохранённой-истории-после-остановки-сервера) проверяет вход, запись 125 г на ревизии 2 и открытие той же записи на симуляторе после остановки сервера. Для MCP используйте [сценарии чтения и правки](development.md#чтение-записи-через-локальный-mcp).
- `DAILY_TEST_DATABASE_URL='<URL отдельной тестовой PostgreSQL>' go test ./internal/httpapi -run '^(TestConfirmedVoiceMeal|TestConfirmedVoiceCorrection)$'` проверяет сохранение двух исходных текстов на соответствующих строках БД. REST-прогон выше проверяет, что эти тексты остаются приватными.
