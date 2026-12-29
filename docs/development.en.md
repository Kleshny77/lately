# Running and testing Lately locally

[Русский](development.md) · **English**

Start with the local demo, which uses fictional records. Run the commands in this guide from the repository root.

[Local demo](#local-demo-environment) · [Server setup](#setup) · [Automated checks](#automated-checks) · [Product and architecture overview (Russian)](product-overview.md)

## What to show in the demo

1. Open a day with several meals loaded from the test API.
2. Find a corrected portion and check that the new weight appears in the history.
3. Stop the demo server and reopen the cached day in the iOS app.
4. Select a week in the web app and export its history as CSV.

The documented demo uses fictional records. Setup, requirements, and checks for each platform follow below.

The [food history demo protocol](demo-protocol.md) includes a component diagram and commands for checking REST, web, and iOS.

## Shared food history module

The `mobile/shared` module uses Ktor to fetch a snapshot and pages of changes. SQLite stores entries and the sync position in one transaction. Each server address and account has a separate cache. The application supplies the store that reads and saves the session secret.

Run the following from the repository root with JDK 25.

```sh
./mobile/gradlew -p mobile :shared:jvmTest
```

The tests use an isolated SQLite database and test HTTP responses. CI also compiles the Android library with SDK 36. To build the static framework for iOS Simulator on an Apple Silicon Mac with Xcode, use `:shared:linkDebugFrameworkIosSimulatorArm64`.

## Demo food history on iOS

On an Apple Silicon Mac, install Xcode with iOS Simulator and set `JAVA_HOME` to JDK 25. Gradle also uses Android SDK 36 when configuring the shared module. Run `python3 scripts/demo.py` from the repository root and leave that terminal open.

Open `mobile/ios/MealHistory.xcodeproj` in Xcode, select the `MealHistory` scheme, and use a dedicated iPhone Simulator. Xcode builds the `HistoryCore` static framework through Gradle. Enter the API address from the demo server output and the temporary key from the indicated file. The list shows three fictional entries. Open the yogurt entry to see 125 g and revision 2. Debug builds on Simulator allow HTTP for `127.0.0.1` and `localhost`. Regular connections use HTTPS.

To run XCUITest, pass the API address, the printed path to the key file, the yogurt ID from `GET /v1/sync/snapshot`, and the Simulator UUID.

```sh
TEST_RUNNER_LATELY_IOS_DEMO_URL="$demo_api" \
TEST_RUNNER_LATELY_IOS_DEMO_KEY="$(cat "$demo_key_file")" \
TEST_RUNNER_LATELY_IOS_DEMO_MEAL_ID="$yogurt_id" \
  xcodebuild test -project mobile/ios/MealHistory.xcodeproj -scheme MealHistory \
    -destination "id=$simulator_id" -derivedDataPath .build/ios-demo-history
```

The test checks sign-in, three entry names, and the weight in revision 2 of the yogurt entry. XCTest skips the check when the demo configuration is missing. Press `Ctrl+C` to stop the demo server after the check.

### Checking cached history after stopping the server

Run both Debug stages on the same dedicated iPhone Simulator with the same build directory. Start the demo server and retrieve its address, the key file, and the yogurt ID as above. Use a fresh storage namespace for every run and keep the server running for the first stage.

```sh
demo_namespace="$(uuidgen)"
TEST_RUNNER_LATELY_IOS_DEMO_NAMESPACE="$demo_namespace" \
TEST_RUNNER_LATELY_IOS_DEMO_URL="$demo_api" \
TEST_RUNNER_LATELY_IOS_DEMO_KEY="$(cat "$demo_key_file")" \
TEST_RUNNER_LATELY_IOS_DEMO_MEAL_ID="$yogurt_id" \
  xcodebuild test -project mobile/ios/MealHistory.xcodeproj -scheme MealHistory \
    -configuration Debug -destination "id=$simulator_id" -derivedDataPath .build/ios-demo-history \
    -parallel-testing-enabled NO \
    -only-testing:MealHistoryUITests/DemoHistoryTests/testOpensDemoHistoryAndCorrectedPortion
```

After the first stage passes, press `Ctrl+C` and wait for the demo script to exit. Verify that `curl --noproxy '*' --max-time 2 -o /dev/null "$demo_api/v1/sync/snapshot"` reports a refused connection. Run the second stage with the same storage namespace and the same ID.

```sh
env -u TEST_RUNNER_LATELY_IOS_DEMO_URL -u TEST_RUNNER_LATELY_IOS_DEMO_KEY \
  TEST_RUNNER_LATELY_IOS_DEMO_NAMESPACE="$demo_namespace" \
  TEST_RUNNER_LATELY_IOS_DEMO_MEAL_ID="$yogurt_id" \
  xcodebuild test -project mobile/ios/MealHistory.xcodeproj -scheme MealHistory \
    -configuration Debug -destination "id=$simulator_id" -derivedDataPath .build/ios-demo-history \
    -parallel-testing-enabled NO \
    -only-testing:MealHistoryUITests/DemoHistoryTests/testOpensCachedDemoHistoryWithServerStopped
```

The second stage relaunches the app and checks the offline status, the three cached entries, and the same yogurt entry at 125 g and revision 2. The app restores its session from Keychain and its history from SQLite. The second stage only needs the entry ID and the test storage namespace.

## Demo food history on Android

Set `JAVA_HOME` to JDK 25 and install Android SDKs 36 and 37, Build Tools 36.0.0, and `platform-tools`. Start the demo server in a separate terminal.

```sh
python3 scripts/demo.py --api-port 18740
```

Start a dedicated Android API 35 emulator, then build and install the Debug APK from the repository root.

```sh
./mobile/gradlew -p mobile :androidApp:assembleDebug
adb install mobile/androidApp/build/outputs/apk/debug/androidApp-debug.apk
```

Open Lately in the emulator and enter the temporary key from the printed file. In the Debug variant with ID `personal.lately.android.demo`, `http://10.0.2.2:18740` connects to the local Go server. Debug restricts HTTP to local addresses. Release uses HTTPS.

For an automated check on a clean emulator, also install the test APK and pass the path printed by the demo server as `demo_key_file`.

```sh
./mobile/gradlew -p mobile :androidApp:assembleDebugAndroidTest
adb install mobile/androidApp/build/outputs/apk/androidTest/debug/androidApp-debug-androidTest.apk
python3 mobile/androidApp/test/smoke_history.py --api http://127.0.0.1:18740 --key-file "$demo_key_file"
```

If several emulators are running, pass `--serial emulator-5554` with the appropriate serial. The scenario verifies three fictional meals and opens the yogurt entry at 125 g, revision 2. To run the emulator check in GitHub Actions, manually start `Kotlin shared CI` with `android_demo` selected.

## Web food history

Local checks require Node.js 24 LTS. Start the Go server with `./scripts/dev.sh` in one terminal. Run these commands from the repository root in another terminal.

```sh
npm --prefix web ci
npm --prefix web run dev
```

Open `http://127.0.0.1:5173` and sign in using the local development key from `.build/dev/token` or your `DAILY_DEV_TOKEN`. Opening an entry requests its current version. Sign in again after refreshing the page.

To download your history, select the start of the week and click Download CSV. The default range covers seven dates up to and including today. The server filters by the stored food date. The file has separate UTC timestamps for saving and eating. If the time of eating is unknown, the cell stays empty.

The CSV preserves measured grams, household measures, or fractions of a prepared dish. When the total dish weight is known, it includes the calculated weight of the fraction. For weighed portions, calories, fat, and carbohydrates come from point values in the pinned composition version. Protein comes from the entry, with separate columns for the lower and upper estimate. Unknown values stay blank. See the [OpenAPI spec](../api/openapi.yaml) for the fields.

In development, Vite forwards sign-in, sign-out, and history requests to `127.0.0.1:8080`. If Go runs on another local port, prefix `npm --prefix web run dev` with `LATELY_WEB_API_PORT=8081`, using the actual port.

Run `npm --prefix web run check` to check types and the HTTP contract. Run `npm --prefix web run build` to generate the site files in `web/dist`.

## Product composition

The internal Go Store creates a product card for an account and saves nutrient values with source links. Each save has its own ID for looking up that exact record.

Amounts, range bounds, and the basis are integers in thousandths of the specified unit. For example, 0.8–1.2 g of fiber per 100 g uses bounds `800` and `1200` and a basis of `100000` with unit `g`. Each entry has a point amount, a complete range, or `NULL` in all amount fields. Point values and range bounds may be `0`. The server stores HTTP(S) source links as provided.

Nutrients from the same label are saved in one transaction as a composition version. The version has one source and its own ID. Saving again creates a new version while the previous version remains available by ID.

Recognized packaging text produces nutrient candidates linked to the source panel and line. An entry such as “(40±15) μg/g” becomes a range of 25–55 μg per 1 g. Sucrose has its own `sucrose` code. A nested “including” row retains the calculation basis from the column header.

In a single-column `Nutrition Facts` table headed `Amount per serving`, the line `Calories 160` means 160 kcal per serving. For `Sodium 0mg 0%`, the stored amount is the printed 0 mg. A row containing only a percentage is flagged for review. [FDA label example](https://www.fda.gov/media/135625/download).

### Estimating protein before composition is confirmed

Include `product_id` when saving a meal. The server uses the latest applicable confirmed protein value per 100 g. Until that is available, it can use a supplied `protein_estimate` in mg per 100 g with a source link or a point value found in the background. The background result checks the recognized label first, then an external catalog.

In a daily summary, `known_protein_mg` is the known total, `estimated_protein_mg` holds estimated contributions, and `total_protein_mg` gives the overall range. A total with an estimated contribution can be shown with “≈”. A household portion retains a range after confirming the composition if its weight is still estimated.

Confirm a composition with `POST /v1/products/{id}/composition-versions` and an idempotency key. A confirmed protein value updates waiting entries through a new revision with the original date and time. The updates are available through regular history sync.

### External nutrient search

Background search supplements saved information from external catalogs. For Open Food Facts, set `DAILY_OPEN_FOOD_FACTS_USER_AGENT` to `Lately/<version> (<contact email or project HTTPS URL>)`. For USDA FoodData Central, pass `DAILY_FOOD_DATA_CENTRAL_API_KEY` at server startup. Store the key outside the repository. With empty external settings, the server checks saved sources.

The lookup order is saved information, Open Food Facts, then USDA. Requests send a public barcode or catalog entry ID. For a single package, the match checks barcode, brand, name, and weight in grams. Open Food Facts provides candidates from its v3.6 API. USDA is also checked when a supported calorie or macro value has a candidate but lacks confirmation. USDA uses Branded Foods values per 100 g with the documented conversion from serving size. Fields derived from percentages of daily values stay blank. USDA includes fiber in carbohydrates, so that measure is excluded from supplementation. USDA coverage varies by market. [API guide](https://fdc.nal.usda.gov/api-guide/) · [Branded Foods data](https://fdc.nal.usda.gov/GBFPD_Documentation/) · [USDA definition of carbohydrates](https://fdc.nal.usda.gov/Foundation_Foods_Documentation/)

For an exact package, unambiguous calorie and macro values from its label or a verified USDA entry fill gaps in the confirmed composition. Values are compared on the same measurement basis. If equally reliable sources disagree, the field stays unknown. Replaying a search keeps the existing version. Composition details can include a nutrient's own `source_url` when it differs from the version source.

After a temporary failure, each catalog can be retried automatically up to twice, after one and five minutes. `Retry-After` can postpone that catalog's check. Another catalog is checked during the current cycle. Scheduled retries for a catalog are cancelled when all applicable values are found. A manual request on a completed card can check a newly configured source. A manual request for a task with a scheduled retry raises its priority while keeping the saved retry time in account.

When USDA is configured, `GET /v1/products/{id}/nutrient-search` returns separate linked results in `external_results`. Open Food Facts also retains `external_result`. `next_attempt_at` gives the next scheduled retry, and `missing_nutrient_codes` gives the gaps among fields supported by configured sources.

Configure the same catalogs for all Lately instances sharing a queue. For Open Food Facts, run one instance per outbound IP. The adapter spaces requests inside a process. Open Food Facts publishes its data under ODbL 1.0. [API terms and limits](https://openfoodfacts.github.io/documentation/docs/Product-Opener/api/) · [v3 schema](https://openfoodfacts.github.io/documentation/docs/Product-Opener/v3/products/get-api-v3-product-code/) · [License](https://openfoodfacts.github.io/openfoodfacts-server/api/tutorials/license-be-on-the-legal-side/)

#### Measuring completeness and response time

The dataset `scripts/fixtures/nutrient_search_packages.json` contains reference values from public sources. The `catalogs` scenario checks a purchase with catalogs alone. The `packages` scenario saves the label text before creating the purchase. Each scenario requires its own empty local PostgreSQL database prefixed `lately_nutrient_audit_` and the `psql` client. The script validates the database before writing, starts the development server, and sends only public identifiers to the catalogs.

```sh
DAILY_SMOKE_DATABASE_URL='postgresql://audit@127.0.0.1:55438/lately_nutrient_audit_catalogs?sslmode=disable' \
  python3 -B scripts/audit_nutrient_search.py --fixtures scripts/fixtures/nutrient_search_packages.json \
  --mode catalogs --deadline-seconds 30 --output report-catalogs.json
```

Repeat with another empty database and `--mode packages --output report-packages.json`. Use identical catalog settings for both runs and run them sequentially. The JSON shows outcomes by catalog and reference value. Timing starts when the purchase is submitted and ends when the first value or check result is published. If the server schedules a retry, its time appears in the report. Label parsing uses prepared text from the stage after OCR. To run the method tests offline, use `python3 -B -m unittest discover -s scripts -p 'test_audit_nutrient_search.py'`.

To measure from a photograph, run text recognition on a public image of the label locally on a Mac.

```sh
swift scripts/recognize_package_label.swift /path/to/label.jpg > /tmp/label.txt
```

Vision reads Russian and English and honors EXIF orientation. Save the output in `panels[].text` in a copy of the dataset, set `source_url` to the photograph, and run `--mode packages`. Compare recognized lines with the photograph to distinguish OCR errors from parsing errors.

### Purchases without a receipt

`POST /v1/inventory/lots/manual` stores a confirmed purchase as a lot and queues the product card for background processing. Pass `Idempotency-Key`, the purchase date `purchased_at`, the amount `quantity_milli`, the unit `quantity_unit`, and one of two fields. `product_id` refers to an existing product. `product` supplies its name and identifying information to match or create the confirmed package.

For two 130 g cans, the received amount is `2000` in `piece` and the package size on the product card is `130000` in `g`. Reusing the key with the same data returns the lot's current balance. Use a fresh key for the next purchase.

## Food entry and portion correction API

The [OpenAPI spec](../api/openapi.yaml) describes sign-in, food and sync routes, units, errors, and HTTP examples.

The Go server stores meals, edits, and command results in PostgreSQL. This scenario uses one nutrient, protein in whole milligrams. Portions are given in grams and the date is explicit. The daily total returns the known sum and the count of entries with a calculated protein value. `null` means a known sum is unavailable. An explicit zero can be saved.

`Idempotency-Key` identifies one command. If the response is lost, the client can send the same key and body again. The server returns the original result even if the entry has subsequently changed. For a new edit, send a new key and the current `revision`. On conflict, the server returns the latest record in `current`.

### Setup

A clean setup requires the Go version in `go.mod`, Docker with Compose, and OpenSSL to generate a local token. Run this command from the repository root.

```sh
./scripts/dev.sh
```

The script waits for PostgreSQL at `127.0.0.1:55438` and starts the Go server at `127.0.0.1:8080`. The server applies missing migrations on startup. The test account key is stored in `.build/dev/token` with mode `600`. Set `DAILY_DEV_TOKEN` to supply your own key.

Press `Ctrl+C` to stop the server. `docker compose -f compose.yaml stop postgres` stops the database and preserves its volume. Running `./scripts/dev.sh` again opens the same data. To use different ports set `DAILY_HTTP_ADDR` or `DAILY_DEV_DB_PORT`. For an already-running database, pass `DAILY_DATABASE_URL` and run the same script. Use a separate development database with fictional records.

### Local demo environment

On macOS or Linux, install Python 3, the Go version in `go.mod`, and matching PostgreSQL versions of `initdb` and `postgres` on `PATH`.

```sh
python3 scripts/demo.py
```

The demo starts temporary PostgreSQL on a private Unix socket, starts the API on a free `127.0.0.1` port, and adds three fictional meals across today and yesterday. Yogurt has two revisions and the apple has an unknown protein value. When the data are ready, the script prints the API address and the sign-in key file path. Pass the file contents as `credential` in `POST /v1/auth/sessions`. Use the printed API address and file path in the examples below.

`Ctrl+C` or `SIGTERM` stops the demo and deletes temporary data. If shutdown cannot be verified, the script prints the directory for diagnosis. The next launch creates a new database and key. Production database and provider settings are excluded from this setup.

On a dedicated demo machine, you can reserve a predictable local API port.

```sh
python3 scripts/demo.py --api-port 18740
```

The client on that machine can use `http://127.0.0.1:18740` on every launch. Read the new sign-in key from the path printed by the demo. The temporary database again contains fictional history. If the port is busy, the new run fails and removes its temporary data. Add `--check` to verify that same port.

#### Checking the demo environment

```sh
python3 scripts/demo.py --check
```

The script opens a separate session, checks three entries, both yogurt revisions, and two daily summaries. It revokes the session, stops the API and PostgreSQL, and removes temporary data. On success it prints one JSON line with `status: "ok"` and counts of checked entries, revisions, and days. A discrepancy, interruption, or cleanup error yields a nonzero exit status.

#### Benchmarking daily nutrition summaries

With the same dependencies, run the command from the repository root.

```sh
python3 scripts/benchmark_daily_nutrition.py
```

The script adds eight fictional meals per day for 30 days, then reads `GET /v1/nutrition/days/{date}` sequentially across 7-day and 30-day windows. Each request uses a dedicated loopback HTTP connection. Before the first pass of each window, it restarts Go and PostgreSQL on the same temporary database. The OS cache remains in place. Timing starts after building, seeding, and signing in, and ends when the response is validated.

The JSON reports milliseconds to the first validated day and to all days in the window. `after_restart` describes one initial pass. For `warm`, the script discards three warm-up runs and records 30 passes. p50 is the median and p95 is ranked at ⌈0.95 × N⌉ among sorted measurements. `summary_requests` includes the first pass, warm-up, and measured repeats. Output appears after cleanup. The current daily summary covers protein and coverage for one day.

#### Web app on the demo environment

Install Node.js 24 LTS and run from the repository root.

```sh
npm --prefix web ci
python3 scripts/demo.py --web
```

When the script prints the address, open `http://127.0.0.1:5174` and sign in with the key file it reports. The browser lets you review the history and change a portion weight. If port 5174 is in use, the script reports an error and stops the processes it started. To run the demo API alone, use `python3 scripts/demo.py` without Node.js.

With the dependencies installed, run the following to verify the web demo.

```sh
python3 scripts/demo.py --web --check
```

The check verifies HTML on port 5174 and requests through Vite. It signs in to the test account, compares the yogurt ID with the direct API response, changes its weight from 125 to 110 g, and reads the entry at revision 3. The edit is scoped to the check's temporary database. After session revocation and cleanup, JSON includes `history_revision_count: 2` for the direct check before the trial edit and `web_verified: true` for the new revision through Vite.

### Checking through HTTP

Exchange the key in `.build/dev/token` for a session token. If you supplied `DAILY_DEV_TOKEN`, set `login_key` to that value.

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

Save a meal. The server returns `id`, `revision: 1`, and `protein_mg: 7000`.

```sh
curl -fsS http://127.0.0.1:8080/v1/meals \
  -H "Authorization: Bearer $session_token" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-meal-1' \
  --data '{"name":"Demo popcorn","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}'
```

A confirmed voice entry can include `"voice_transcript":"I ate yogurt yesterday.\nAbout 150 grams."` in the same request body. Set the validated name, date, and weight in the usual fields. The server stores the original transcript and returns the existing meal format. Retry with the same command and key.

Substitute the returned ID. Run the correction request twice. Both responses should contain the same `id`, `grams: 28`, `revision: 2`, and `protein_mg: 3500`.

```sh
meal_id='returned-id'
curl -fsS -X PATCH "http://127.0.0.1:8080/v1/meals/$meal_id/portion" \
  -H "Authorization: Bearer $session_token" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-correct-1' \
  --data '{"grams":28,"revision":1}'

curl -fsS "http://127.0.0.1:8080/v1/meals/$meal_id/revisions" \
  -H "Authorization: Bearer $session_token"
curl -fsS http://127.0.0.1:8080/v1/nutrition/days/2026-11-24 \
  -H "Authorization: Bearer $session_token"
```

The example assumes a fresh database. History contains two versions, while the daily summary shows one meal and 3500 mg of protein.

A second sign-in gives the same account a different token. Send the token for the particular session you want to revoke.

```sh
curl -fsS -X DELETE http://127.0.0.1:8080/v1/auth/session \
  -H "Authorization: Bearer $session_token"
unset session_token login_key
```

### OpenID Connect sign-in

To use a provider, set `DAILY_AUTH_MODE=oidc`, `DAILY_OIDC_ISSUER` (HTTPS), and `DAILY_OIDC_CLIENT_ID`. Run `go run ./cmd/server` with `DAILY_DATABASE_URL`. The listener is available on loopback. The test key is reserved for `development`, which `scripts/dev.sh` enables.

The client obtains a nonce through `POST /v1/auth/challenges`, includes it in the provider sign-in request, and exchanges the ID token through `POST /v1/auth/sessions`. The client handles the OAuth redirect, `state` validation, and PKCE. All clients in this setup use a single registered provider audience. The device stores the session token in secure storage.

### Linking Telegram

To enable explicit linking in `oidc` mode, pass `DAILY_TELEGRAM_BOT_TOKEN` through the server environment and store it outside the repository. The route is disabled until configured. The `development` mode leaves it disabled.

With an active Lately Bearer token, send `POST /v1/auth/telegram/link` and JSON with a single `init_data` field containing the original `Telegram.WebApp.initData` string. Success returns an empty `204`. The link belongs to the current session owner. It only records the association.

### Sync

The initial `GET /v1/sync/snapshot` returns the food history and cursor. Pass it as `after` in `GET /v1/sync/changes` to receive new entries, edits, and deletions. The client stores each page and its cursor in one local transaction. On `410 snapshot_required`, fetch a new snapshot.

Restoring an older copy can assign the same cursor to different events. If histories diverge or continuity is uncertain, set `DAILY_SYNC_REQUIRE_SNAPSHOT=true` on every recovered API instance and restart each one before admitting clients. With a test account session, verify that every valid changes request returns `410 snapshot_required` and that the snapshot contains the expected IDs. Clients must replace cached history even when the cursor is unchanged. Keep the previous cache and pending commands if the snapshot fails.

This mode applies to all accounts and increases download volume. Keep it enabled until every client, including offline devices, has reconciled its state. The first successful snapshot is insufficient. The default is off. This setting neither recovers missing operations nor blocks writes. Reconcile accepted commands separately and stop the former server before resuming writes.

Before a schema update, stop older server instances to ensure that every running process logs changes.

### Reading an entry through local MCP

In development, a local MCP client can use `http://127.0.0.1:8080/mcp` with Streamable HTTP. MCP reads the same store as REST. Its key permits reading an entry by ID in the development account.

```sh
mkdir -p .build/dev
key_file="$(mktemp .build/dev/mcp-read.XXXXXXXX)"
printf 'mcp_read_' > "$key_file"
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' >> "$key_file"
export DAILY_MCP_READ_TOKEN_SHA256="$(openssl dgst -sha256 -r "$key_file" | cut -d ' ' -f 1)"
printf 'MCP key file: %s\n' "$key_file"
./scripts/dev.sh
```

Set the MCP URL ending in `/mcp` and `Authorization: Bearer <file contents>`. Call `get_meal` with `{"meal_id":"<REST entry ID>"}`. It returns the same weight, protein, and version as `GET /v1/meals/{id}`. The app session token is used separately for REST.

### Correcting a portion through local MCP

Generate a separate `mcp_write_` key for corrections. Each key enables one tool at `/mcp`. The read key enables `get_meal` and the write key enables `correct_meal_portion`. To use both tools, configure two connections with separate keys. Both hashes can be set before the same server start.

```sh
mkdir -p .build/dev
key_file="$(mktemp .build/dev/mcp-write.XXXXXXXX)"
printf 'mcp_write_' > "$key_file"
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' >> "$key_file"
export DAILY_MCP_WRITE_TOKEN_SHA256="$(openssl dgst -sha256 -r "$key_file" | cut -d ' ' -f 1)"
printf 'MCP key file: %s\n' "$key_file"
./scripts/dev.sh
```

Pass the entry ID, current revision, and new weight to `correct_meal_portion`.

```json
{"meal_id":"<entry ID>","grams":28,"revision":1,"idempotency_key":"correct-demo-1"}
```

If the response is lost, resend all original arguments. The same key works for retrying the correction through REST. On conflict the tool returns `revision_conflict` and the latest record in `current`. After resolving the conflict, use a fresh key for a new edit. The maximum source revision through MCP is 9007199254740990 so that JSON represents integers exactly.

To revoke access, remove the corresponding hash from the environment and restart the server. Removing both hashes disables the route. To rotate a key, generate a new file and restart the server with its new hash.

### OAuth access to MCP

In `oidc` mode, set `DAILY_MCP_OAUTH_RESOURCE_URL` to the canonical HTTPS URL with the exact `/mcp` path and `DAILY_MCP_OAUTH_CLIENT_ID` to the primary OAuth client ID. Additional pre-registered IDs may be supplied in `DAILY_MCP_OAUTH_ADDITIONAL_CLIENT_IDS` as a JSON string array such as `["other-assistant"]`. Every MCP client ID must be unique and distinct from the app and Alice client IDs. The server verifies the RS256 signature, exact resource audience, and whether the signed `azp` matches a configured ID. The issuer comes from `DAILY_OIDC_ISSUER`.

Go listens on loopback. The HTTPS proxy forwards `/mcp` and `/.well-known/oauth-protected-resource/mcp` with the canonical `Host` or the exact loopback listener address. When present, `Origin` must match the public resource origin. The server builds discovery and `WWW-Authenticate` links from the configured URL.

To enable owner access, set `DAILY_MCP_OAUTH_SUBJECT` to the owner's verified `sub` for the same provider. With the variable empty, discovery is available and a verified token receives `403 access_denied`.

The owner grants access through `PUT /v1/mcp/grant` with their app session token. Pass `scopes` explicitly from `meals:read`, `meals:write`, and `inventory:write`. A repeated PUT may keep or reduce existing scopes. `DELETE /v1/mcp/grant` revokes the grant immediately. A new OAuth client ID is required to add scopes to an existing grant or grant access again after revocation.

The `/v1/mcp/grant*` routes manage the primary client. For any configured client, grant, narrow, or revoke access using `PUT /v1/mcp/connections/grant?client_id=…` or `DELETE /v1/mcp/connections/grant?client_id=…`. Use `GET` and `PUT /v1/mcp/connections/diary?client_id=…` to view and update the diary level of a selected active client. Each request takes one URL-encoded `client_id` and the owner's app session token. Only that client's permissions are affected.

`GET /v1/mcp/connections` lists configured IDs for the owner in configuration order, starting with the primary client. The list also includes connections that have never been granted access or have been revoked.

The owner enables recording repeat preparations separately for each connection. Read or change this setting with an application session using `GET` or `PUT /v1/mcp/connections/cooking?client_id=…`. Send `{"enabled":true}` to enable it. Recording is off by default and requires `inventory:write` in both the current grant and OAuth token. Preview keeps its existing access rules when recording is disabled.

`resolve_prepared_batch_repeat` finds prior batches and previews the ingredients, amounts, and eligible lots. For a short request, the server previews a familiar recipe after three saved preparations if the products, quantities, and units are proven identical across all matching history. Before the third preparation is saved, ask one question to clarify the recipe. For an explicit request to use the same recipe, pass `same_recipe: true` and the dish name. Ask which batch to repeat when prior recipes differ or include unknown ingredients. Show the plan and obtain the owner's confirmation before calling `confirm_prepared_batch_repeat` with `confirmed: true`, the source batch, the exact debits, and the idempotency key. The server checks current stock before recording. Retrying the same arguments returns the original batch. Eating is recorded separately.

For each `/mcp` request, the server verifies the token and intersects its scopes with the current grant. A missing grant returns `403 access_denied`. An empty intersection returns `403 insufficient_scope`. After full revocation, the same token gets `401 invalid_token`.

`meals:read` enables `get_meal` and `meals:write` enables `correct_meal_portion`. With both scopes, both tools are available. Pass a `meal_id` from the owner's history. IDs absent from that account return `meal_not_found`.

In `get_meal` details, `confirmed_protein_source_url` links to the protein source in the saved composition version. Show the full link when asked or in meal details, and always label values in `protein_estimate` as estimates.

With `meals:read`, `explain_daily_protein_change` takes a date in `YYYY-MM-DD` format. It returns the current summary and the contribution of the latest linked change to one meal. It distinguishes known, estimated, and unknown contributions for adjacent revisions. With two numeric contributions, it returns the change in each bound of the displayed range. `meal_web_path` opens the entry after sign-in. To get an absolute `meal_url` in OAuth mode, set `DAILY_WEB_ORIGIN` to the public HTTPS origin of the web app, such as `https://app.example.test`.

With `meals:read`, `list_meals_for_date` lists up to 20 weighed entries for `date` and indicates truncation. After selection and confirmation, `repeat_meal` with `meals:read` and `meals:write` takes `source_meal_id`, the displayed `source_revision`, the new date, optional `grams`, and `idempotency_key`. The new entry uses the saved composition of the selected meal. Retry with the same parameters and key.

Portion corrections use the same argument and retry contract as local MCP. To remove write access while retaining read access, narrow the grant to `{"scopes":["meals:read"]}`. New requests are checked against the updated grant.

OAuth tool `record_receipt_label` requires `inventory:write` in both the token and current grant. Use the specific purchase’s `lot_id` from `resolve_current_stock`. Label verification candidates do not prove availability. Transcribe the photographed GTIN and full variant into `identity`, and the visible panel sides and verbatim text into `panels` (`side`, `text`). Retry with the same `idempotency_key` and arguments. Clarify unreadable details or ambiguous lots. Never infer package size from the total weight.

The result includes `reading_id`, `product_id` and `lot_id`. The server verifies the lot at write time and includes its ID in the retry fingerprint. The product card stores the reading without a persistent lot reference. The source URL uses the MCP origin and the reading path. Opening it requires an owner session and REST routing on that origin. With an MCP-only proxy, use the authenticated /v1/products/{product_id}/package-readings/{reading_id} path on the application server. The server receives text only. Background reconciliation links matching receipt lines. Automatic macro confirmation requires an exact product variant in grams. Resolving a barcode-only card’s receipt line does not confirm its macros.

For `record_manual_purchase`, add the separate `inventory:write` scope in OAuth and in the owner's grant. The tool takes the same purchase fields as REST with `idempotency_key` in its arguments. The key is shared between MCP and REST. If you receive `manual_product_unresolved`, clarify the product before retrying.

`resolve_current_stock` uses the same `inventory:write` scope for reading. Pass a `query` with the product name and exact pack size when known, such as “180 g yogurt”. The tool groups lots with positive balances by confirmed product card. The owner chooses when several lots match. Physical counts appear separately as dated observations without lot links. Older purchases provide history. The tool returns `needs_check` if a count could overlap. Quantities are decimal strings in thousandths of the specified unit.

For `explain_current_stock`, pass the exact `name` and `quantity_unit` of an inventory group. This read tool uses `inventory:write` and returns the latest physical count, current balance bounds, and signed movements that contribute to them. New lots contribute their current balance with known consumption already reflected. Consumption linked to a lot with unconfirmed timing is listed separately. Amounts are decimal strings in thousandths of the unit. Recipe availability accounts for expiration dates.

With the same scope, `set_stock_lot_expiry` saves the printed expiration date of a selected lot. Pass `lot_id`, the new `expires_on`, and the saved `expected_expires_on`. Both date fields are required and accept `null`. On conflict, reread the expiration before changing it. The REST equivalent is `PUT /v1/inventory/lots/{id}/expiry`. Save the date as unknown if the package shows only its manufacture date or if the label or cutoff time is ambiguous. A purchase date or reference data alone is insufficient to determine a lot's expiration date.

In `resolve_current_stock`, a lot stays available on its expiration date with the `today` label. At the start of the next local day, it appears in `expiry_checks` as `expired`. `unknown` means a date is missing. `expiry_as_of` gives the comparison date in the IANA zone `DAILY_INVENTORY_TIMEZONE`, which defaults to UTC. For Moscow time, set `DAILY_INVENTORY_TIMEZONE=Europe/Moscow` at server startup.

In `GET /v1/inventory/current`, the physical range and latest count describe the stock at home. `recipe_available_milli` gives the positive minimum for a recipe after accounting for expiration on the same local date. If an expired lot might be part of a count, that count only establishes physical quantity. Later confirmed purchases count separately toward recipe availability.

`record_stock_meal` and `complete_meal_stock_debit` require both `meals:write` and `inventory:write` in the OAuth token and in the owner's current grant. For an entry, pass the confirmed date, name, consumed `grams`, and `idempotency_key`. Specify the selected lot and physical amount in `stock_debit` or set `stock_debit_pending_reason` to `lot_unknown` or `unit_unknown`. `quantity_milli` is a string, such as `"1000"` in `piece` for one package. An identical retry through MCP or REST returns the original meal. MCP also reports the original debit status even if that debit was completed later.

After an interruption, call `check_stock_meal_recording` from the same account with the original `record_stock_meal` arguments and `idempotency_key`. The same scopes apply. On `confirmed`, `recording` contains the original meal and debit result. `unconfirmed` means confirmation is unavailable. To retry recording, send the same arguments and key from the same account. If the key or original arguments are lost, check the history first.

`record_meal_items` records up to 12 items in order under the same scopes. For an item with a known portion, pass `recording` with the date, name, grams, and its own `idempotency_key`. For food without stock consumption, omit both inventory fields. To request a weight, pass `needs_grams` with the date, name, and key. After receiving the weight, submit the clarified item alone with the key and date from its result. Each item reports whether it was recorded, needs grams, was rejected with a reason, or remains unconfirmed. After an interruption, reuse the original arguments and keys in the same confirmed account.

To complete a debit, pass the original `meal_id`, confirmed `lot_id`, `quantity_milli`, and `quantity_unit` to `complete_meal_stock_debit`. A mismatch between the meal's known product and the lot product blocks a new debit. If the response is lost, resend the same arguments. Completion only updates the debit status. The existing meal keeps its date, weight, and revision.

`refine_stock_meal` clarifies the confirmed product card and, optionally, the grams of an already recorded meal. Both write scopes are required. Pass `meal_id`, the current `revision`, `product_id`, and `idempotency_key`. For confirmed consumption, pass `stock_debit` with the lot, quantity as a string, and unit. If the debit could affect a manual count, provide the known `consumed_at` or identify `count_id` and set `position` to `before` or `after`. A confirmed ordering is enough in the latter case.

With `timing_unknown`, the meal has already been refined. The balance stays unchanged until the ordering is clarified, and `time_count` identifies the relevant count. With `requires_exact_time`, the count has a broader name or uses a different unit. Confirming lot consumption then requires the actual `consumed_at`. Supply a current revision and a new key for new information. A retry with the old key returns the original result.

To find a lot superseded by a manual count, pass `include_historical_lots: true` to `resolve_current_stock`. Use `historical_lots` when clarifying an earlier meal. Its quantities refer to lot accounting, while the verified manual count remains a separate record.

OAuth makes `correct_prepared_meal_portion` available when both `meals:write` and `inventory:write` are active in the token and owner grant. For a meal linked to a prepared batch, pass `meal_id`, `revision`, `basis: "whole"`, the confirmed fraction of the full batch in `fraction` with integer `numerator` and `denominator`, and `idempotency_key`. Retry the same correction with the same key in MCP or in `PATCH /v1/meals/{id}/prepared-portion`. On a revision conflict, read the current entry before making a new edit. The result contains the updated meal. The batch balance is available through `GET /v1/prepared-batches/{id}`.

For `get_diary_day`, the owner sets the access level through `PUT /v1/mcp/grant/diary` with an app session token and body `{"access":"events"}`. With `diary:read`, the tool returns confirmed events. The `transcript` level and additional `diary:transcript:read` scope allow original text. Lately advertises these scopes in discovery. Configure their issuance separately with the OAuth provider. The `off` level disables diary access on the next request while preserving existing nutrition permissions.

Call the tool with `{"date":"2026-11-24"}`. A page contains up to 20 entries by default. You can set `limit` from 1 to 100 and pass the previous page's `next_after` as `after` for the same date. The result is limited to 256 KiB across both MCP representations. On `result_too_large`, lower `limit`. If one entry exceeds the limit, use `GET /v1/diary/days/{date}` with the app session token.

`get_remaining_habits` shows goals and portions remaining for the calendar `date` (`YYYY-MM-DD`). It requires a separate OAuth scope, `habits:read`, and the owner's active read grant for that connection. Request `habits:read` at connection time and configure its issuance with the OAuth provider. The owner manages access in Connections or through `PUT /v1/mcp/grant/habits` with an app session and `{"enabled":true}`. Access is disabled by default. `GET` returns the setting and `false` disables reading from the next request. To continue, pass `next_after` as `after` with the same date.

`get_latest_weight` returns the account's latest recorded weight in kilograms and its timestamp. With no measurements, it returns `{"latest":null}`. The tool takes no arguments. It requires the OAuth provider's `health:weight:read` scope and owner consent for the configured connection. The owner can enable it in Connections or through `PUT /v1/mcp/grant/weight` with an app session and `{"enabled":true}`. Access is disabled by default. `{"enabled":false}` disables the tool from the next request and retains existing nutrition access.

### Account linking for the Alice skill

In `oidc` mode, set `DAILY_ALICE_OAUTH_RESOURCE_URL` to the canonical HTTPS URL with path `/alice/webhook`, `DAILY_ALICE_OAUTH_CLIENT_ID` to a separate OAuth client ID, and `DAILY_ALICE_SKILL_ID` to the skill ID. The provider must issue an access token for this client with the exact audience and the `alice:invoke` scope.

The owner grants consent through `PUT /v1/alice/grant` with an app session token and `{"enabled":true}`. `{"enabled":false}` revokes consent from the next request. `POST /alice/webhook` checks the OAuth Bearer token and active consent for the configured skill, then returns a protocol 1.0 response. Account records stay intact during the linking check. [Authentication format for Yandex Dialogs](https://www.yandex.ru/dev/dialogs/alice/doc/ru/auth/make-skill).

The command «Отметь витамины» (“Mark vitamins”) logs the existing simple habit «Витамины» with the additional `alice:habits:write` scope. The date comes from the request timestamp and `meta.timezone`. A repeat of the same message confirms the original mark even after midnight. Revoking the grant also blocks retries.

### Automated checks

```sh
DAILY_TEST_DATABASE_URL='postgresql://development:development@127.0.0.1:55438/lately_dev?sslmode=disable' ./scripts/check.sh
```

The example uses the default Compose address. For another database, set its URL in `DAILY_TEST_DATABASE_URL`. The script checks `gofmt`, runs `go vet`, builds the server, and runs tests with `-race`. Integration tests create a random schema for each scenario and remove it at the end. Use a development database. Without `DAILY_TEST_DATABASE_URL`, a local run checks authorization and input validation. GitHub Actions requires an address for a separate PostgreSQL database.

In GitHub Actions, `Go checks` also validates OpenAPI and tests sessions, revocation, and persistence after an API restart through `scripts/dev.sh` with a separate Compose database. When a run from a branch of this repository fails, `CI incidents` opens an issue tagged `ci-failure` with the run link and exact commit.

To test the handler locally, install `bash` and `jq` and run the following from the repository root.

```sh
python3 -B -m unittest discover -s scripts -p 'test_ci_incident.py'
```

The test runs the Bash step from [CI incidents](../.github/workflows/ci-failure.yml) with a local substitute for `gh` and fictional responses. It checks issue creation, repeated delivery, a match on the next page, and behavior on a failed listing. Unittest skips it if `bash` or `jq` is unavailable.
