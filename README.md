# Lately

Личная история о питании, движении, сне, привычках и самочувствии.

## Общий модуль истории питания

Модуль `mobile/shared` загружает снимок и страницы изменений через Ktor. SQLite хранит записи и позицию синхронизации в одной транзакции. Кэш разделён по адресу сервера и аккаунту. Секрет сессии читает и сохраняет хранилище, которое передаёт приложение.

Для проверки на JDK 25 выполните из корня репозитория:

```sh
./mobile/gradlew -p mobile :shared:jvmTest
```

Тесты используют отдельную SQLite и тестовые HTTP-ответы. В CI также компилируется Android-библиотека с SDK 36. Статический фреймворк для iOS Simulator можно собрать на Mac с Apple Silicon и Xcode задачей `:shared:linkDebugFrameworkIosSimulatorArm64`.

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

### Чтение записи через локальный MCP

В режиме разработки можно открыть `http://127.0.0.1:8080/mcp` для локального MCP-клиента со Streamable HTTP. Сервер берёт запись из того же хранилища, что REST. Ключ даёт право прочитать запись development-аккаунта по ID.

```sh
mkdir -p .build/dev
key_file="$(mktemp .build/dev/mcp-read.XXXXXXXX)"
printf 'mcp_read_' > "$key_file"
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' >> "$key_file"
export DAILY_MCP_READ_TOKEN_SHA256="$(openssl dgst -sha256 -r "$key_file" | cut -d ' ' -f 1)"
printf 'MCP key file: %s\n' "$key_file"
./scripts/dev.sh
```

В настройках MCP-клиента укажите адрес `/mcp` и заголовок `Authorization: Bearer <содержимое файла>`. Вызовите `get_meal` с `{"meal_id":"<ID из REST>"}`. Результат содержит ту же граммовку, белок и версию, что `GET /v1/meals/{id}`. Токен сессии приложения используется отдельно для REST.

### Правка порции через локальный MCP

Для правки создайте отдельный ключ с префиксом `mcp_write_`. Каждый ключ открывает на `/mcp` один инструмент. Ключ чтения открывает `get_meal`, ключ правки – `correct_meal_portion`. Если нужны оба инструмента, настройте два подключения с разными ключами. Оба хеша можно задать перед одним запуском сервера.

```sh
mkdir -p .build/dev
key_file="$(mktemp .build/dev/mcp-write.XXXXXXXX)"
printf 'mcp_write_' > "$key_file"
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' >> "$key_file"
export DAILY_MCP_WRITE_TOKEN_SHA256="$(openssl dgst -sha256 -r "$key_file" | cut -d ' ' -f 1)"
printf 'MCP key file: %s\n' "$key_file"
./scripts/dev.sh
```

Подставьте ID записи, её текущую версию и новый вес в аргументы `correct_meal_portion`.

```json
{"meal_id":"<ID записи>","grams":28,"revision":1,"idempotency_key":"correct-demo-1"}
```

Если ответ потерялся, повторите исходные аргументы целиком. Ключ действует и для повтора этой правки через REST. При конфликте инструмент возвращает `revision_conflict` и текущую запись в поле `current`. После решения конфликта используйте новый ключ для новой правки. Для точной передачи целых чисел через JSON максимальная исходная версия в MCP составляет 9007199254740990.

Чтобы отозвать доступ, удалите соответствующий хеш из окружения и перезапустите сервер. После удаления обоих хешей маршрут закрывается. Для замены ключа сгенерируйте новый файл и перезапустите сервер с новым хешем.

### Доступ к MCP через OAuth

В режиме `oidc` задайте `DAILY_MCP_OAUTH_RESOURCE_URL` с каноническим HTTPS-адресом и точным путём `/mcp`, а также `DAILY_MCP_OAUTH_CLIENT_ID` с ID отдельного OAuth-клиента. Сервер проверяет access token Keycloak с подписью RS256, клиентом из этой настройки и точной аудиторией ресурса. Issuer берётся из `DAILY_OIDC_ISSUER`.

Go слушает loopback. HTTPS-прокси передаёт запросы к `/mcp` и `/.well-known/oauth-protected-resource/mcp` с каноническим `Host` или точным адресом loopback-слушателя. При наличии `Origin` он должен совпадать с origin публичного ресурса. Сервер строит ссылки discovery и `WWW-Authenticate` из настроенного адреса.

Чтобы открыть доступ владельцу, задайте `DAILY_MCP_OAUTH_SUBJECT` с его подтверждённым `sub` у того же провайдера. Если переменная пуста, discovery работает, но проверенный токен получает `403 access_denied`.

Владелец назначает доступ запросом `PUT /v1/mcp/grant` с токеном собственной сессии приложения. В теле передайте только `{"scopes":["meals:read","meals:write"]}` или нужное подмножество. Повторный PUT может оставить текущие права или сузить их. `DELETE /v1/mcp/grant` отзывает разрешение сразу. Для повторной выдачи после отзыва нужен новый OAuth client ID.

На каждом запросе к `/mcp` сервер проверяет токен и пересекает его scopes с текущим разрешением. При отсутствии разрешения ответ `403 access_denied`. При пустом пересечении ответ `403 insufficient_scope`. После полного отзыва тот же токен получает `401 invalid_token`.

С правом `meals:read` доступен инструмент `get_meal`. Передайте `meal_id` записи из аккаунта владельца. Для чужого или отсутствующего ID возвращается `meal_not_found`. С правом только `meals:write` список инструментов пока пуст.

### Автоматические проверки

```sh
DAILY_TEST_DATABASE_URL='postgresql://development:development@127.0.0.1:55438/lately_dev?sslmode=disable' ./scripts/check.sh
```

В примере используется адрес Compose по умолчанию. Для другой базы укажите её URL в `DAILY_TEST_DATABASE_URL`. Скрипт проверяет `gofmt`, запускает `go vet`, собирает сервер и запускает тесты с `-race`. Интеграционные тесты создают отдельную случайную схему на каждый сценарий и удаляют её при завершении. Используйте базу для разработки. Без `DAILY_TEST_DATABASE_URL` при локальном запуске выполняется проверка авторизации и входных данных. В GitHub Actions адрес отдельной базы PostgreSQL обязателен.

В GitHub Actions `Go checks` также валидирует OpenAPI и проверяет сессии, отзыв и сохранение записи после перезапуска API через `scripts/dev.sh` с отдельной Compose-базой. При падении прогона с ветки этого репозитория `CI incidents` открывает задачу с меткой `ci-failure`, ссылкой на прогон и точным коммитом.
