# Lately

Личная история о питании, движении, сне, привычках и самочувствии. Порядок разработки и критерии приёмки собраны в [бэклоге](BACKLOG.md).

## API записи еды и исправления порции

[Тикет 01](docs/tickets/01-meal-api.md) описывает первый коммит по файлам, все маршруты API, транзакцию исправления и результаты проверок.

Сервер на Go хранит приёмы пищи, правки и результаты команд в PostgreSQL. Нутриент в этом сценарии один — белок в целых миллиграммах. Порция задаётся в граммах, дата — явно. Итог за дату возвращает известную сумму и количество записей с рассчитанным белком. `null` означает, что известной суммы пока нет. Нулевое значение можно сохранить явно.

`Idempotency-Key` обозначает одну команду. Клиент повторяет тот же ключ и тело, если ответ потерялся. Сервер возвращает исходный результат, даже если запись позже изменилась. Для новой правки нужен новый ключ и текущая `revision`. При конфликте сервер отдаёт актуальную запись в поле `current`.

### Запуск

Нужны Go из `go.mod` и отдельная база PostgreSQL. Пример поднимает временную базу на локальном порту с помощью Docker.

```sh
docker run --rm -d --name lately-db -p 127.0.0.1:55438:5432 \
  -e POSTGRES_PASSWORD=development -e POSTGRES_DB=lately_dev postgres:18
docker exec lately-db pg_isready -h 127.0.0.1 -U postgres -d lately_dev

export DAILY_DATABASE_URL='postgres://postgres:development@127.0.0.1:55438/lately_dev?sslmode=disable'
export DAILY_DEV_TOKEN="$(openssl rand -hex 24)"
go run ./cmd/server
```

`DAILY_HTTP_ADDR` по умолчанию равен `127.0.0.1:8080`. Сервер слушает только loopback и принимает токен одного тестового аккаунта. Миграции применяются при старте. Для запуска используйте тестовую базу и вымышленные записи.

### Проверка через HTTP

Используйте тот же `DAILY_DEV_TOKEN` в терминале с запросами. Сервер вернёт `id`, `revision: 1` и `protein_mg: 7000`.

```sh
curl -fsS http://127.0.0.1:8080/v1/meals \
  -H "Authorization: Bearer $DAILY_DEV_TOKEN" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-meal-1' \
  --data '{"name":"Тестовый попкорн","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}'
```

Подставьте полученный ID. Выполните запрос правки дважды. Оба ответа должны содержать тот же `id`, `grams: 28`, `revision: 2` и `protein_mg: 3500`.

```sh
meal_id='полученный-id'
curl -fsS -X PATCH "http://127.0.0.1:8080/v1/meals/$meal_id/portion" \
  -H "Authorization: Bearer $DAILY_DEV_TOKEN" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-correct-1' \
  --data '{"grams":28,"revision":1}'

curl -fsS "http://127.0.0.1:8080/v1/meals/$meal_id/revisions" \
  -H "Authorization: Bearer $DAILY_DEV_TOKEN"
curl -fsS http://127.0.0.1:8080/v1/nutrition/days/2026-11-24 \
  -H "Authorization: Bearer $DAILY_DEV_TOKEN"
```

Пример рассчитан на свежую базу. История содержит две версии, суточная сводка — один приём пищи и 3500 мг белка.

### Автоматические проверки

```sh
DAILY_TEST_DATABASE_URL="$DAILY_DATABASE_URL" ./scripts/check.sh
```

Скрипт проверяет `gofmt`, запускает `go vet`, собирает сервер и запускает тесты с `-race`. Интеграционные тесты создают отдельную случайную схему на каждый сценарий и удаляют её при завершении. Используйте базу для разработки. Без `DAILY_TEST_DATABASE_URL` при локальном запуске выполняется проверка авторизации и входных данных. В GitHub Actions адрес отдельной базы PostgreSQL обязателен.

Проверку в GitHub Actions можно найти под именем `Go checks`. При падении прогона с ветки этого репозитория `CI incidents` открывает задачу с меткой `ci-failure`, ссылкой на прогон и точным коммитом.
