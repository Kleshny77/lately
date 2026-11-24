# Lately

Личная история о питании, движении, сне, привычках и самочувствии.

## Мобильные клиенты

Приложения на SwiftUI и Jetpack Compose открывают одну историю питания. Общий модуль `mobile/shared` загружает снимок и страницы изменений через Ktor. Записи и курсор хранит SQLite. Секрет сессии хранится в Keychain на iOS и в зашифрованном хранилище с ключом Android Keystore. При открытии сначала читается локальная история, затем загружаются обновления.

Для разработки запустите сервер командой `./scripts/dev.sh` и создайте тестовый приём пищи по примеру ниже. В мобильном приложении введите ключ из `.build/dev/token`. В сборках Debug адрес сервера на iOS Simulator – `http://127.0.0.1:8080`, на Android Emulator – `http://10.0.2.2:8080`. Для Release требуется HTTPS. Мобильный экран открывает и обновляет историю. Для входа через браузер понадобится подключение провайдера на клиенте.

- **iOS.** На Mac с Apple Silicon, установленным Xcode и JDK откройте `mobile/ios/MealHistory.xcodeproj`. Выберите схему `MealHistory` и iPhone Simulator. Xcode вызывает Gradle Wrapper для сборки статического фреймворка `HistoryCore`.
- **Android.** Откройте каталог `mobile` в Android Studio с настроенным JDK и Android SDK 37. Выберите `androidApp` и Android Emulator. APK можно собрать из `mobile` командой `./gradlew :androidApp:assembleDebug`.
- **Проверки.** В каталоге `mobile` запустите `./gradlew :shared:jvmTest`. Для нативных проверок поднимите из корня `python3 scripts/mobile_fixture.py`. Запустите тесты схемы `MealHistory` на iPhone Simulator. Для Android установите Debug APK на отдельный эмулятор и запустите `python3 mobile/androidApp/test/smoke_history.py` из корня. Тесты открывают одну и ту же вымышленную запись, останавливают приложение и затем открывают её из кэша при недоступном сервере.

## API записи еды и исправления порции

В [OpenAPI](api/openapi.yaml) описаны маршруты входа, питания и синхронизации, единицы измерения, ошибки и примеры HTTP.

Сервер на Go хранит приёмы пищи, правки и результаты команд в PostgreSQL. Нутриент в этом сценарии один — белок в целых миллиграммах. Порция задаётся в граммах, дата — явно. Итог за дату возвращает известную сумму и количество записей с рассчитанным белком. `null` означает, что известной суммы пока нет. Нулевое значение можно сохранить явно.

`Idempotency-Key` обозначает одну команду. Клиент повторяет тот же ключ и тело, если ответ потерялся. Сервер возвращает исходный результат, даже если запись позже изменилась. Для новой правки нужен новый ключ и текущая `revision`. При конфликте сервер отдаёт актуальную запись в поле `current`.

### Запуск

Для запуска с чистого окружения нужны Go из `go.mod`, Docker с Compose и OpenSSL для генерации локального токена. Из корня репозитория выполните одну команду.

```sh
./scripts/dev.sh
```

Скрипт дожидается PostgreSQL на `127.0.0.1:55438` и запускает Go-сервер на `127.0.0.1:8080`. Сервер применяет недостающие миграции при старте. Ключ входа в тестовый аккаунт хранится в `.build/dev/token` с правами `600`. Можно передать свой ключ через `DAILY_DEV_TOKEN`.

`Ctrl+C` останавливает сервер. `docker compose -f compose.yaml stop postgres` останавливает БД с сохранением её тома. Повторный `./scripts/dev.sh` откроет те же данные. Если порты заняты, можно задать `DAILY_HTTP_ADDR` или `DAILY_DEV_DB_PORT`. Для отдельной уже запущенной базы передайте `DAILY_DATABASE_URL` и запускайте тот же скрипт. Используйте отдельную базу для разработки и вымышленные записи.

### Проверка через HTTP

Обменяйте ключ из `.build/dev/token` на токен сессии. При использовании своего `DAILY_DEV_TOKEN` подставьте его в переменную `login_key`.

```sh
login_key="$(cat .build/dev/token)"
session_token=$(
  printf '%s' "$login_key" |
    python3 -c 'import json, sys; json.dump({"credential": sys.stdin.read()}, sys.stdout)' |
    curl -fsS http://127.0.0.1:8080/v1/auth/sessions \
      -H 'Content-Type: application/json' --data-binary @- |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["access_token"])'
)
```

Сохраните приём пищи. Сервер вернёт `id`, `revision: 1` и `protein_mg: 7000`.

```sh
curl -fsS http://127.0.0.1:8080/v1/meals \
  -H "Authorization: Bearer $session_token" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-meal-1' \
  --data '{"name":"Тестовый попкорн","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}'
```

Подставьте полученный ID. Выполните запрос правки дважды. Оба ответа должны содержать тот же `id`, `grams: 28`, `revision: 2` и `protein_mg: 3500`.

```sh
meal_id='полученный-id'
curl -fsS -X PATCH "http://127.0.0.1:8080/v1/meals/$meal_id/portion" \
  -H "Authorization: Bearer $session_token" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-correct-1' \
  --data '{"grams":28,"revision":1}'

curl -fsS "http://127.0.0.1:8080/v1/meals/$meal_id/revisions" \
  -H "Authorization: Bearer $session_token"
curl -fsS http://127.0.0.1:8080/v1/nutrition/days/2026-11-24 \
  -H "Authorization: Bearer $session_token"
```

Пример рассчитан на свежую базу. История содержит две версии, суточная сводка — один приём пищи и 3500 мг белка.

Второй вход выдаёт другой токен для того же аккаунта. Чтобы отозвать одну сессию, отправьте её токен.

```sh
curl -fsS -X DELETE http://127.0.0.1:8080/v1/auth/session \
  -H "Authorization: Bearer $session_token"
unset session_token login_key
```

### Вход через OpenID Connect

Для запуска с провайдером задайте `DAILY_AUTH_MODE=oidc`, `DAILY_OIDC_ISSUER` (HTTPS) и `DAILY_OIDC_CLIENT_ID`. Запустите `go run ./cmd/server` с `DAILY_DATABASE_URL`. Слушатель доступен на loopback. Тестовый ключ используется только в режиме `development`, который включает `scripts/dev.sh`.

Клиент получает nonce через `POST /v1/auth/challenges`, передаёт его в запросе входа к провайдеру и обменивает полученный ID-токен через `POST /v1/auth/sessions`. Клиент отвечает за OAuth-переход, проверку состояния (`state`) и PKCE. Все клиенты этой конфигурации используют один зарегистрированный audience провайдера. Устройство хранит полученный токен сессии в защищённом хранилище.

### Синхронизация

Первый запрос `GET /v1/sync/snapshot` отдаёт историю питания и курсор. Передайте его как `after` в `GET /v1/sync/changes`, чтобы получить новые записи, правки и удаления. Клиент сохраняет страницу и курсор в одной локальной транзакции. При ответе `410 snapshot_required` загрузите новый снимок.

Перед обновлением схемы остановите прежние экземпляры сервера, чтобы все запущенные процессы записывали изменения в журнал.

### Автоматические проверки

```sh
DAILY_TEST_DATABASE_URL='postgresql://development:development@127.0.0.1:55438/lately_dev?sslmode=disable' ./scripts/check.sh
```

В примере используется адрес Compose по умолчанию. Для другой базы укажите её URL в `DAILY_TEST_DATABASE_URL`. Скрипт проверяет `gofmt`, запускает `go vet`, собирает сервер и запускает тесты с `-race`. Интеграционные тесты создают отдельную случайную схему на каждый сценарий и удаляют её при завершении. Используйте базу для разработки. Без `DAILY_TEST_DATABASE_URL` при локальном запуске выполняется проверка авторизации и входных данных. В GitHub Actions адрес отдельной базы PostgreSQL обязателен.

В GitHub Actions `Go checks` также валидирует OpenAPI и проверяет сессии, отзыв и сохранение записи после перезапуска API через `scripts/dev.sh` с отдельной Compose-базой. При падении прогона с ветки этого репозитория `CI incidents` открывает задачу с меткой `ci-failure`, ссылкой на прогон и точным коммитом.
