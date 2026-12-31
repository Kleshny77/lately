package nutrition

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const latestNutritionTestSchema = 44

func openNutritionTestPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for PostgreSQL tests")
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	var suffix [8]byte
	rand.Read(suffix[:])
	schema := fmt.Sprintf("nutrition_%x", suffix)
	schemaIdentifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schemaIdentifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+schemaIdentifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openNutritionTestPoolAtVersion(t *testing.T, version int) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	schemas := [...]string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
		manualStockPurchasesSchema, nutrientSearchRetriesSchema, nutrientSourceAttemptsSchema, mealProteinEstimatesSchema,
		nutrientSourceDeferralSchema, voiceMealSchema, voiceMealRevisionSchema, telegramLaunchesSchema,
		mcpDiaryGrantSchema, stockMealTimingSchema, stockLotExpirySchema, mealConsumedAtSchema, replaceMealStockDebitSchema,
		mcpHabitsGrantSchema, mcpWeightGrantSchema, foodDayNightsSchema, foodDayPreferencesSchema, preparedPortionNutrientsSchema,
		mcpRepeatCookingGrantSchema, nutrientConfirmationSchema, stockPackageOperationsSchema, componentStockMealsSchema, lotCompositionSchema, mealStockPortionSchema,
	}
	if version < 1 || version > len(schemas) {
		t.Fatalf("unsupported historical schema version %d", version)
	}
	for _, statement := range schemas[:version] {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (version integer PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations (version) SELECT generate_series(1, $1::integer)`, version); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestUpgradeLinkedStockPortionFromVersionFortyThree(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 43)
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	fixture := inventoryFixture{t: t, store: store, pool: pool}
	receipt := fixture.receipt(inventoryOwner, "Тестовая крупа", "g", 300_000, time.Now().Add(-time.Hour))
	lot := fixture.receive(inventoryOwner, receipt, time.Time{})
	const operation = "historical-direct-weight"
	input := CreateMeal{Name: "Тестовая порция", Date: "2026-11-24", Grams: 120,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 120_000, QuantityUnit: "g"}}
	// Use the original write shape, with no explicit evidence of a linked portion.
	meal, err := store.apply(ctx, inventoryOwner, operation, createMealOperation, input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		meal, err := insertRecordedWeightMeal(ctx, tx, inventoryOwner, input, pgtype.UUID{})
		if err != nil {
			return Meal{}, err
		}
		return meal, recordStockDebit(ctx, tx, inventoryOwner, meal.ID, *input.StockDebit, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var follows bool
	if err := pool.QueryRow(ctx, `SELECT follows_portion FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2`,
		inventoryOwner, meal.ID).Scan(&follows); err != nil || follows {
		t.Fatalf("historical debit unexpectedly follows portion: %t, %v", follows, err)
	}
	if replay, err := store.Create(ctx, inventoryOwner, operation, input); err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("historical debit replay = %+v, %v", replay, err)
	}
	if corrected, err := store.Correct(ctx, inventoryOwner, "historical-weight-correction", meal.ID,
		CorrectPortion{Revision: meal.Revision, Grams: 100}); err != nil || corrected.Grams != 100 {
		t.Fatalf("historical meal correction = %+v, %v", corrected, err)
	}
	expectPreparedLotBalance(t, store, lot, 180_000)
	state, err := store.MealStockDebit(ctx, inventoryOwner, meal.ID)
	if err != nil || state.Debit == nil || *state.Debit != *input.StockDebit {
		t.Fatalf("historical debit changed: %+v, %v", state, err)
	}
}

func TestUpgradePreparedPortionNutrients(t *testing.T) {
	for _, version := range []int{36, 37} {
		t.Run(fmt.Sprintf("from version %d", version), func(t *testing.T) {
			testUpgradePreparedPortionNutrients(t, version)
		})
	}
}

func testUpgradePreparedPortionNutrients(t *testing.T, version int) {
	t.Helper()
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, version)
	store := NewStore(pool)
	const account = "historical-prepared-owner"
	const operation = "historical-prepared-portion"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	var preferences FoodDayPreferences
	if version == 37 {
		preferences = FoodDayPreferences{TimeZone: new("Europe/Moscow"), Bedtime: new("04:00")}
		if _, err := store.SetFoodDayPreferences(ctx, account, preferences); err != nil {
			t.Fatal(err)
		}
	}
	var batch string
	if err := pool.QueryRow(ctx, `INSERT INTO prepared_batches
		(account_id, operation_id, fingerprint, name, yield_grams, remaining_numerator, remaining_denominator)
		VALUES ($1, 'historical-batch', $2, 'Historical batch', 100, 3, 4) RETURNING id::text`,
		account, make([]byte, sha256.Size)).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	// Use the original write shape and serialization to prove replay compatibility.
	legacy := struct {
		Date     string                `json:"date"`
		Basis    string                `json:"basis"`
		Fraction PreparedBatchFraction `json:"fraction"`
	}{"2026-12-04", "whole", PreparedBatchFraction{Numerator: 1, Denominator: 4}}
	before, err := store.apply(ctx, account, operation, "create_prepared_portion/"+batch, legacy, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, grams, prepared_batch_id, prepared_fraction_numerator,
			 prepared_fraction_denominator, prepared_protein_mg)
			VALUES ($1, 'Historical batch', $2::text::date, 25, $3, 1, 4, 1251) RETURNING `+newPreparedMealColumns,
			account, legacy.Date, batch))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetFoodDayPreferences(ctx, account); err != nil || !reflect.DeepEqual(got, preferences) {
		t.Fatalf("migrated food day preferences = %+v, want %+v, error=%v", got, preferences, err)
	}

	got, err := store.PreparedPortionNutrients(ctx, account, before.ID)
	want := PreparedPortionNutrition{MealID: before.ID, Revision: before.Revision, Nutrients: []PreparedPortionNutrient{
		{NutrientCode: "protein", Unit: "g", Amount: "1.251"},
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated portion nutrition = %+v, want %+v, error=%v", got, want, err)
	}
	after, err := store.CreatePreparedPortion(ctx, account, operation, batch, CreatePreparedPortion{
		Date: legacy.Date, Basis: legacy.Basis, Fraction: legacy.Fraction,
	})
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("historical portion replay = %+v, want %+v, error=%v", after, before, err)
	}
	var revision, rows, cursor int
	if err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM prepared_portion_nutrients), sync_cursor
		FROM accounts WHERE id=$1`, account).Scan(&revision, &rows, &cursor); err != nil ||
		revision != latestNutritionTestSchema || rows != 0 || cursor != 1 {
		t.Fatalf("migration changed saved write: schema=%d nutrient rows=%d cursor=%d error=%v", revision, rows, cursor, err)
	}
}

func TestUpgradeFoodDayNightsFromVersionThirtyFive(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 35)
	store := NewStore(pool)
	const account = "historical-owner"
	const foodDate = "2026-12-04"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	input := CreateMeal{Name: "Date-only test meal", Date: foodDate, Grams: 100}
	before, err := store.Create(ctx, account, "before-night-schema", input)
	if err != nil {
		t.Fatal(err)
	}
	var beforeVersion int
	var noNightTable bool
	if err := pool.QueryRow(ctx, `SELECT max(version), to_regclass('food_day_nights') IS NULL
		FROM schema_migrations`).Scan(&beforeVersion, &noNightTable); err != nil || beforeVersion != 35 || !noNightTable {
		t.Fatalf("historical version=%d, absent night table=%v, error=%v", beforeVersion, noNightTable, err)
	}
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("migrated version=%d, error=%v", version, err)
	}
	replayed, err := store.Create(ctx, account, "before-night-schema", input)
	if err != nil || !reflect.DeepEqual(replayed, before) {
		t.Fatalf("meal replay after migration = %+v, error=%v", replayed, err)
	}
	empty, err := store.GetFoodDayNight(ctx, account, foodDate)
	if err != nil || empty != (FoodDayNight{Date: foodDate}) {
		t.Fatalf("night after migration = %+v, error=%v", empty, err)
	}

	start := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	wake := start.Add(5 * time.Hour)
	zone := "UTC"
	for _, invalidTuple := range [][3]any{
		{start, nil, nil}, {nil, wake, nil}, {nil, nil, zone},
		{start, wake, nil}, {start, nil, zone}, {nil, wake, zone},
	} {
		_, err := pool.Exec(ctx, `INSERT INTO food_day_nights
			(account_id, food_date, revision, starts_at, wakes_at, time_zone)
			VALUES ($1, $2::text::date, 1, $3, $4, $5)`, account, foodDate, invalidTuple[0], invalidTuple[1], invalidTuple[2])
		var sqlErr *pgconn.PgError
		if !errors.As(err, &sqlErr) || sqlErr.Code != "23514" {
			t.Fatalf("partial night tuple was not rejected by CHECK: %v, error=%v", invalidTuple, err)
		}
	}
	written, err := store.SetFoodDayNight(ctx, account, FoodDayNight{
		Date: foodDate, StartsAt: &start, WakesAt: &wake, TimeZone: &zone,
	})
	if err != nil || written.Revision != 1 {
		t.Fatalf("first confirmation after migration = %+v, error=%v", written, err)
	}
}

func TestUpgradeMealConsumedAtPreservesOldOperations(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 31)
	store := NewStore(pool)
	const account = "legacy-account"
	const operation = "legacy-create"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	input := CreateMeal{Name: "Legacy meal", Date: "2024-04-04", Grams: 100}
	before, err := store.Create(ctx, account, operation, input)
	if err != nil {
		t.Fatal(err)
	}
	const legacyBody = `{"name":"Legacy meal","date":"2024-04-04","grams":100,"protein_mg_per_100g":null}`
	expectedDigest := sha256.Sum256([]byte("create_meal\n" + legacyBody))
	var fingerprint []byte
	var hasConsumedAt bool
	if err := pool.QueryRow(ctx, `SELECT fingerprint, response ? 'consumed_at' FROM meal_operations
		WHERE account_id=$1 AND operation_id=$2`, account, operation).Scan(&fingerprint, &hasConsumedAt); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fingerprint, expectedDigest[:]) || hasConsumedAt {
		t.Fatal("old operation no longer matches the original JSON contract")
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Snapshot(ctx, account)
	if err != nil || snapshot.Cursor != 1 || len(snapshot.Meals) != 1 ||
		!reflect.DeepEqual(snapshot.Meals[0], before) || snapshot.Meals[0].ConsumedAt != nil {
		t.Fatalf("legacy meal after migration = %+v, %v", snapshot, err)
	}
	replayed, err := store.Create(ctx, account, operation, input)
	if err != nil || !reflect.DeepEqual(replayed, before) {
		t.Fatalf("legacy operation replay = %+v, %v", replayed, err)
	}
	var mealCount, cursor int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM meals WHERE account_id=$1), sync_cursor
		FROM accounts WHERE id=$1`, account).Scan(&mealCount, &cursor); err != nil {
		t.Fatal(err)
	}
	if mealCount != 1 || cursor != 1 {
		t.Fatalf("legacy replay wrote an extra meal or change: %d, %d", mealCount, cursor)
	}
}

// Seed the correction using the columns available before the consumption-time migration.
func correctPortionBeforeConsumedAt(ctx context.Context, store *Store, account, operation, id string, input CorrectPortion) (Meal, error) {
	return store.applyWithRevisionTranscript(ctx, account, operation, "correct_portion/"+id, input, syncUpsert, input.VoiceTranscript, func(tx pgx.Tx) (Meal, error) {
		return readMeal(tx.QueryRow(ctx, `UPDATE meals SET grams=$4, household_portion=NULL, revision=revision+1
			WHERE account_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL AND prepared_batch_id IS NULL RETURNING `+productMealColumns+absentMealConsumedAtColumn,
			account, id, input.Revision, input.Grams))
	})
}

func TestUpgradeMCPWeightGrantFromVersionThirtyFour(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 34)
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id) VALUES ('existing-account');
		INSERT INTO account_identities (issuer, subject, account_id) VALUES ('issuer','subject','existing-account');
		INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write,
			can_inventory_write, diary_access, can_read_habits, revoked_at)
		VALUES ('issuer','active','subject','existing-account','resource',true,false,true,'events',true,NULL),
		       ('issuer','revoked','subject','existing-account','resource',false,true,false,'transcript',false,clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(g) ORDER BY client_id)::text FROM mcp_grants g`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(pool).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var after string
	var defaultOff bool
	var version int
	err := pool.QueryRow(ctx, `
		SELECT jsonb_agg(to_jsonb(g) - 'can_read_weight' - 'can_repeat_cooking' ORDER BY client_id)::text, bool_and(NOT can_read_weight),
		       (SELECT max(version) FROM schema_migrations)
		FROM mcp_grants g`).Scan(&after, &defaultOff, &version)
	if err != nil || after != before || !defaultOff || version != latestNutritionTestSchema {
		t.Fatalf("migrated grant columns changed or weight access enabled (version=%d, error=%v)", version, err)
	}
}

func TestUpgradeMCPHabitsGrantFromVersionThirtyThree(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 33)
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id) VALUES ('existing-account');
		INSERT INTO account_identities (issuer, subject, account_id) VALUES ('issuer','subject','existing-account');
		INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write,
			can_inventory_write, diary_access, revoked_at)
		VALUES ('issuer','active','subject','existing-account','resource',true,false,true,'events',NULL),
		       ('issuer','revoked','subject','existing-account','resource',false,true,false,'transcript',clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(g) ORDER BY client_id)::text FROM mcp_grants g`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(pool).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var after string
	var defaultOff bool
	var version int
	err := pool.QueryRow(ctx, `
		SELECT jsonb_agg(to_jsonb(g) - 'can_read_habits' - 'can_read_weight' - 'can_repeat_cooking' ORDER BY client_id)::text, bool_and(NOT can_read_habits),
		       (SELECT max(version) FROM schema_migrations)
		FROM mcp_grants g`).Scan(&after, &defaultOff, &version)
	if err != nil || after != before || !defaultOff || version != latestNutritionTestSchema {
		t.Fatalf("migrated grant columns changed or habits access enabled (version=%d, error=%v)", version, err)
	}
}

func TestUpgradeNutrientConfirmationFromVersionThirtyNine(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 39)
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id) VALUES ('nutrient-owner');
		INSERT INTO food_products (account_id, id, name) VALUES
			('nutrient-owner', 'a1000000-0000-0000-0000-000000000001', 'Test package');
		INSERT INTO food_product_composition_versions (account_id, product_id, id, source_url) VALUES
			('nutrient-owner', 'a1000000-0000-0000-0000-000000000001',
			 'a1000000-0000-0000-0000-000000000002', 'https://example.test/old-label');
		INSERT INTO food_product_nutrients (account_id, product_id, composition_version_id,
			nutrient_code, amount_milli, unit, basis_milli, basis_unit)
			VALUES ('nutrient-owner', 'a1000000-0000-0000-0000-000000000001',
			        'a1000000-0000-0000-0000-000000000002', 'fat', 0, 'g', 100000, 'g');
		INSERT INTO product_nutrient_searches (id, account_id, product_id) VALUES
			('a1000000-0000-0000-0000-000000000003', 'nutrient-owner', 'a1000000-0000-0000-0000-000000000001');
		INSERT INTO product_nutrient_search_source_attempts (search_id, source, result) VALUES
			('a1000000-0000-0000-0000-000000000003', 'legacy',
			 '{"source":"legacy","status":"found","official_label":true,"source_url":"https://example.test/catalogue"}')`); err != nil {
		t.Fatal(err)
	}
	store := NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	composition, err := store.ProductComposition(ctx, "nutrient-owner", "a1000000-0000-0000-0000-000000000001", "a1000000-0000-0000-0000-000000000002")
	if err != nil || len(composition.Nutrients) != 1 || composition.Nutrients[0].SourceURL != "https://example.test/old-label" ||
		composition.Nutrients[0].AmountMilli == nil || *composition.Nutrients[0].AmountMilli != 0 {
		t.Fatalf("migration changed existing composition evidence: %+v, error %v", composition, err)
	}
	var official bool
	var version int
	if err := pool.QueryRow(ctx, `SELECT official_label, (SELECT max(version) FROM schema_migrations)
		FROM product_nutrient_search_source_attempts WHERE source='legacy'`).Scan(&official, &version); err != nil ||
		official || version != latestNutritionTestSchema {
		t.Fatalf("migration certified an old checkpoint or did not upgrade: %v, version %d, error %v", official, version, err)
	}
}

func TestUpgradeMCPRepeatCookingGrantFromVersionThirtyEight(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 38)
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id) VALUES ('existing-account');
		INSERT INTO account_identities (issuer, subject, account_id) VALUES ('issuer','subject','existing-account');
		INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write,
			can_inventory_write, diary_access, can_read_habits, can_read_weight, revoked_at)
		VALUES ('issuer','active','subject','existing-account','resource',true,false,true,'events',true,true,NULL),
		       ('issuer','revoked','subject','existing-account','resource',false,true,false,'off',false,false,clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(g) ORDER BY client_id)::text FROM mcp_grants g`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(pool).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var after string
	var defaultOff bool
	var version int
	err := pool.QueryRow(ctx, `
		SELECT jsonb_agg(to_jsonb(g) - 'can_repeat_cooking' ORDER BY client_id)::text, bool_and(NOT can_repeat_cooking),
		       (SELECT max(version) FROM schema_migrations)
		FROM mcp_grants g`).Scan(&after, &defaultOff, &version)
	if err != nil || after != before || !defaultOff || version != latestNutritionTestSchema {
		t.Fatalf("migrated grant changed or repeat cooking enabled (version=%d, error=%v)", version, err)
	}
}

func TestUpgradeMCPDiaryGrantFromVersionTwentyEight(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 28)
	store := NewStore(pool)
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id) VALUES ('existing-account');
		INSERT INTO account_identities (issuer, subject, account_id) VALUES ('issuer','subject','existing-account');
		INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write, can_inventory_write, revoked_at)
		VALUES ('issuer','active','subject','existing-account','resource',true,false,true,NULL),
		       ('issuer','revoked','subject','existing-account','resource',false,true,false,clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(g) ORDER BY client_id)::text FROM mcp_grants g`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var after string
	var defaultOff bool
	var version int
	err := pool.QueryRow(ctx, `
		SELECT jsonb_agg(to_jsonb(g) - 'diary_access' - 'can_read_habits' - 'can_read_weight' - 'can_repeat_cooking' ORDER BY client_id)::text, bool_and(diary_access = 'off'),
		       (SELECT max(version) FROM schema_migrations)
		FROM mcp_grants g`).Scan(&after, &defaultOff, &version)
	if err != nil || after != before || !defaultOff || version != latestNutritionTestSchema {
		t.Fatalf("migrated grant columns changed or default access missing (version=%d, error=%v)", version, err)
	}
	_, err = pool.Exec(ctx, `UPDATE mcp_grants SET diary_access='unsupported' WHERE client_id='active'`)
	var check *pgconn.PgError
	if !errors.As(err, &check) || check.Code != "23514" {
		t.Fatalf("unsupported diary access did not fail the database check: %v", err)
	}
}

func snapshotBeforePreparedPortions(t *testing.T, pool *pgxpool.Pool, account string) SyncSnapshot {
	t.Helper()
	ctx := t.Context()
	var snapshot SyncSnapshot
	if err := pool.QueryRow(ctx, `SELECT sync_cursor FROM accounts WHERE id=$1`, account).Scan(&snapshot.Cursor); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT `+newWeightMealColumns+` FROM meals
		WHERE account_id=$1 AND deleted_at IS NULL ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Meals, err = pgx.AppendRows([]Meal{}, rows, func(row pgx.CollectableRow) (Meal, error) {
		return readMeal(row)
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func snapshotMigrationData(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	snapshot := snapshotRecoveryRehearsal(t, pool)
	// Upgrading may only add a NULL lot reference to pre-existing records.
	for _, table := range []string{"food_product_composition_versions", "product_package_readings", "meals"} {
		if _, ok := snapshot[table]; !ok {
			continue
		}
		var projection string
		var linked int
		err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(data ORDER BY data),'[]')::text,count(*) FILTER (WHERE lot IS NOT NULL)
 FROM (SELECT to_jsonb(r)-'source_lot_id' AS data,to_jsonb(r)->>'source_lot_id' AS lot FROM `+pgx.Identifier{table}.Sanitize()+` AS r) legacy`).Scan(&projection, &linked)
		if err != nil || linked != 0 {
			t.Fatalf("%s: unexpected lot links %d: %v", table, linked, err)
		}
		snapshot[table] = projection
	}
	if _, ok := snapshot["meal_stock_debits"]; ok {
		var projection string
		var linked int
		err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(data ORDER BY data),'[]')::text,
			count(*) FILTER (WHERE follows) FROM (
				SELECT to_jsonb(d)-'follows_portion' AS data,
				COALESCE((to_jsonb(d)->>'follows_portion')::boolean,false) AS follows FROM meal_stock_debits d
			) legacy`).Scan(&projection, &linked)
		if err != nil || linked != 0 {
			t.Fatalf("historical debits unexpectedly follow portions: %d, %v", linked, err)
		}
		snapshot["meal_stock_debits"] = projection
	}
	// Compare receipt lots by their original columns across the new nullable source fields.
	var lots string
	err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(l) ORDER BY to_jsonb(l)), '[]')::text FROM (
		SELECT id, account_id, receipt_id, item_position, received_quantity_milli, remaining_quantity_milli,
			quantity_unit, received_at FROM inventory_lots
	) AS l`).Scan(&lots)
	if err != nil {
		t.Fatal(err)
	}
	snapshot["inventory_lots"] = lots
	// Compare historical meal rows without fields introduced by later migrations.
	var meals string
	err = pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(row_data ORDER BY row_data), '[]')::text FROM (
		SELECT to_jsonb(m) - ARRAY['product_id','protein_estimate_mg_per_100g','protein_estimate_source_url','voice_transcript','consumed_at','source_lot_id'] AS row_data
		FROM meals AS m
	) projected`).Scan(&meals)
	if err != nil {
		t.Fatal(err)
	}
	snapshot["meals"] = meals
	var revisions string
	err = pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(row_data ORDER BY row_data), '[]')::text FROM (
		SELECT to_jsonb(r) - 'voice_transcript' AS row_data FROM meal_revisions AS r
	) projected`).Scan(&revisions)
	if err != nil {
		t.Fatal(err)
	}
	snapshot["meal_revisions"] = revisions
	return snapshot
}

// Existing debits did not record physical timing. Compare their complete legacy
// projection and verify that the migration left all of the new fields unset.
func snapshotLegacyDebitsAfterTimingUpgrade(t *testing.T, pool *pgxpool.Pool, snapshot map[string]string) {
	t.Helper()
	var debits string
	var timed int
	err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(row_data ORDER BY row_data), '[]')::text,
		count(*) FILTER (WHERE has_timing) FROM (
			SELECT to_jsonb(d) - ARRAY['id','spent_not_before','spent_not_after','time_count_id','count_position','follows_portion'] AS row_data,
				spent_not_before IS NOT NULL OR spent_not_after IS NOT NULL OR time_count_id IS NOT NULL OR count_position IS NOT NULL AS has_timing
			FROM meal_stock_debits d
		) projected`).Scan(&debits, &timed)
	if err != nil || timed != 0 {
		t.Fatalf("legacy debits unexpectedly have timing evidence: count=%d, error=%v", timed, err)
	}
	snapshot["meal_stock_debits"] = debits
}

// Populate historical schemas with the original writes, before the queue hook exists.
func createReceiptBeforeNutrientSearch(ctx context.Context, store *Store, account string, input CreateReceipt) (Receipt, bool, error) {
	input, err := normalizeReceipt(input)
	if err != nil {
		return Receipt{}, false, err
	}
	var receipt Receipt
	var created bool
	err = pgx.BeginFunc(ctx, store.db, func(tx pgx.Tx) error {
		receipt, created, err = saveReceipt(ctx, tx, account, input)
		return err
	})
	return receipt, created, err
}

const historicalReceiptStockLotColumns = stockLotBaseColumns + `, NULL::text, NULL::text, NULL::timestamptz, NULL::date, NULL::text, NULL::timestamptz`

func receiveStockLotBeforeNutrientSearch(ctx context.Context, store *Store, account string, input ReceiveStockLot) (StockLot, bool, error) {
	var lot StockLot
	var created bool
	err := pgx.BeginFunc(ctx, store.db, func(tx pgx.Tx) error {
		var err error
		lot, created, err = saveStockLot(ctx, tx, account, input, historicalReceiptStockLotColumns)
		return err
	})
	return lot, created, err
}

func (f *inventoryFixture) receiptBeforeNutrientSearch(account, name, unit string, amount int64, purchasedAt time.Time) Receipt {
	f.t.Helper()
	f.receipts++
	receipt, created, err := createReceiptBeforeNutrientSearch(f.t.Context(), f.store, account, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: fmt.Sprint(f.receipts), FP: "3"},
		PurchasedAt:    purchasedAt,
		Items:          []ReceiptItem{{Name: name, QuantityMilli: amount, QuantityUnit: unit, LineTotalKopecks: new(int64(12300))}},
	})
	if err != nil || !created {
		f.t.Fatalf("seed legacy receipt = %+v: %v", receipt, err)
	}
	return receipt
}

func (f *inventoryFixture) receiveBeforeNutrientSearch(account string, receipt Receipt, at time.Time) StockLot {
	f.t.Helper()
	lot, created, err := receiveStockLotBeforeNutrientSearch(f.t.Context(), f.store, account,
		ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created {
		f.t.Fatalf("seed legacy lot = %+v: %v", lot, err)
	}
	if !at.IsZero() {
		if _, err := f.pool.Exec(f.t.Context(), `UPDATE inventory_lots SET received_at=$3 WHERE account_id=$1 AND id=$2`,
			account, lot.ID, at); err != nil {
			f.t.Fatal(err)
		}
	}
	return lot
}

func prepareCompositionBeforeNutrientSearch(t *testing.T, f *inventoryFixture, product Product, nutrient ProductNutrientInput) ProductComposition {
	t.Helper()
	ctx := t.Context()
	var productID pgtype.UUID
	if err := productID.Scan(product.ID); err != nil {
		t.Fatal(err)
	}
	var composition ProductComposition
	err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		composition, err = saveProductComposition(ctx, tx, inventoryOwner, productID, ProductCompositionInput{
			SourceURL: "https://example.test/label", Nutrients: []ProductNutrientInput{nutrient},
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return composition
}

func TestUpgradeReceiptAndProductIdentity(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema,
		productNutrientRangeSchema, productCompositionSchema, mealCompositionSchema, receiptSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 9)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	const account = "existing-owner"
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	var productID, receiptID string
	if err := pool.QueryRow(ctx, `INSERT INTO food_products (account_id, name)
		VALUES ($1, 'Тестовый товар') RETURNING id::text`, account).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	purchasedAt := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	if err := pool.QueryRow(ctx, `INSERT INTO food_receipts (account_id, fn, fd, fp, purchased_at, store_name)
		VALUES ($1, '1', '2', '3', $2, '') RETURNING id::text`, account, purchasedAt).Scan(&receiptID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO food_receipt_items (account_id, receipt_id, position, name, quantity_milli, quantity_unit)
		VALUES ($1, $2, 1, 'Тестовый товар', 1000, 'piece')`, account, receiptID); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	product, err := store.Product(ctx, account, productID)
	if err != nil || product.Name != "Тестовый товар" || product.Identity != nil {
		t.Fatalf("unexpected old product: %+v, %v", product, err)
	}
	receipt, err := store.Receipt(ctx, account, receiptID)
	if err != nil || len(receipt.Items) != 1 || receipt.Items[0].Name != product.Name || receipt.Items[0].Identity != nil || receipt.Items[0].ProductID != nil {
		t.Fatalf("unexpected old receipt: %+v, %v", receipt, err)
	}
	input := CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    purchasedAt,
		Items:          []ReceiptItem{{Name: "Тестовый товар", QuantityMilli: 1000, QuantityUnit: "piece"}},
	}
	replayed, created, err := store.CreateReceipt(ctx, account, input)
	if err != nil || created || !reflect.DeepEqual(replayed, receipt) {
		t.Fatalf("unexpected old receipt replay: %+v, created=%t, %v", replayed, created, err)
	}
}

func TestUpgradeConfirmedStockFromVersionTen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 10)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}

	const account = "existing-owner"
	const operation = "existing-create"
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	identity := &ProductIdentity{GTIN: "4006381333931"}
	product, err := store.CreateProductCard(ctx, account, CreateProduct{Name: "Тестовый товар", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	receipt, created, err := createReceiptBeforeNutrientSearch(ctx, store, account, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []ReceiptItem{{Name: product.Name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: identity}},
	})
	if err != nil || !created || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
		t.Fatalf("seed receipt = %+v, created=%t, error=%v", receipt, created, err)
	}
	input := CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 56, ProteinMgPer100g: new(int(12500))}
	meal, err := store.Create(ctx, account, operation, input)
	if err != nil {
		t.Fatal(err)
	}
	// The pre-stock command must have the exact v10 payload fingerprint.
	wantFingerprint := sha256.Sum256([]byte("create_meal\n" + `{"name":"Test meal","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}`))
	var gotFingerprint []byte
	err = pool.QueryRow(ctx, `SELECT fingerprint FROM meal_operations WHERE account_id=$1 AND operation_id=$2`, account, operation).
		Scan(&gotFingerprint)
	if err != nil || !reflect.DeepEqual(gotFingerprint, wantFingerprint[:]) {
		t.Fatalf("existing fingerprint = %x, want %x (error: %v)", gotFingerprint, wantFingerprint, err)
	}
	before := snapshotBeforePreparedPortions(t, pool, account)

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, lots, debits int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM inventory_lots), (SELECT count(*) FROM meal_stock_debits)`).Scan(&version, &lots, &debits)
	if err != nil || version != latestNutritionTestSchema || lots != 0 || debits != 0 {
		t.Fatalf("upgrade yielded version=%d, lots=%d, debits=%d, error=%v", version, lots, debits, err)
	}
	replay, err := store.Create(ctx, account, operation, input)
	if err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("v10 replay changed from %+v to %+v: %v", meal, replay, err)
	}
	after, err := store.Snapshot(ctx, account)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("v10 snapshot changed from %+v to %+v: %v", before, after, err)
	}
	saved, err := store.Receipt(ctx, account, receipt.ID)
	if err != nil || !reflect.DeepEqual(receipt, saved) {
		t.Fatalf("v10 receipt changed from %+v to %+v: %v", receipt, saved, err)
	}
	lot, created, err := store.ReceiveStockLot(ctx, account, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created || lot.ReceivedQuantityMilli != 1000 || lot.RemainingQuantityMilli != 1000 {
		t.Fatalf("v10 receipt could not be explicitly confirmed: %+v created=%t, error=%v", lot, created, err)
	}
}

func TestUpgradeDeferredStockFromVersionEleven(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 11)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	const account = "existing-owner"
	const operation = "confirmed-stock-before-upgrade"
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	receipt, created, err := createReceiptBeforeNutrientSearch(ctx, store, account, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []ReceiptItem{{Name: "Тестовый творог", QuantityMilli: 1000, QuantityUnit: "piece"}},
	})
	if err != nil || !created {
		t.Fatalf("cannot seed receipt = %+v created=%t: %v", receipt, created, err)
	}
	lot, created, err := receiveStockLotBeforeNutrientSearch(ctx, store, account, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created {
		t.Fatalf("cannot seed lot = %+v created=%t: %v", lot, created, err)
	}
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	input := CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 180, StockDebit: &debit}
	meal, err := store.Create(ctx, account, operation, input)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotBeforePreparedPortions(t, pool, account)
	writtenBeforeUpgrade := fmt.Sprintf(`{"name":"Test meal","date":"2026-11-24","grams":180,"protein_mg_per_100g":null,"stock_debit":{"lot_id":%q,"quantity_milli":1000,"quantity_unit":"piece"}}`, lot.ID)
	wantFingerprint := sha256.Sum256([]byte("create_meal\n" + writtenBeforeUpgrade))
	var fingerprint []byte
	err = pool.QueryRow(ctx, `SELECT fingerprint FROM meal_operations WHERE account_id=$1 AND operation_id=$2`, account, operation).
		Scan(&fingerprint)
	if err != nil || !reflect.DeepEqual(fingerprint, wantFingerprint[:]) {
		t.Fatalf("v11 fingerprint = %x, want %x: %v", fingerprint, wantFingerprint, err)
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	replay, err := store.Create(ctx, account, operation, input)
	if err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("v11 command replay changed from %+v to %+v: %v", meal, replay, err)
	}
	after, err := store.Snapshot(ctx, account)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("v11 snapshot changed from %+v to %+v: %v", before, after, err)
	}
	state, err := store.MealStockDebit(ctx, account, meal.ID)
	if err != nil || state.Status != "completed" || state.Reason != "" || state.Debit == nil || *state.Debit != debit {
		t.Fatalf("v11 debit state = %+v: %v", state, err)
	}
	saved, err := store.StockLot(ctx, account, lot.ID)
	if err != nil || saved.ReceivedQuantityMilli != 1000 || saved.RemainingQuantityMilli != 0 {
		t.Fatalf("v11 lot changed after replay: %+v: %v", saved, err)
	}
	var version, pending int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM meal_pending_stock_debits)`).Scan(&version, &pending)
	if err != nil || version != latestNutritionTestSchema || pending != 0 {
		t.Fatalf("upgrade yielded version=%d pending=%d: %v", version, pending, err)
	}
}

func TestUpgradePhysicalStockCountsFromVersionTwelve(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema, pendingStockSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 12)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	const account = "existing-owner"
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	receipt, created, err := createReceiptBeforeNutrientSearch(ctx, store, account, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []ReceiptItem{{Name: "Яйца", QuantityMilli: 2000, QuantityUnit: "piece", LineTotalKopecks: new(int64(30000))}},
	})
	if err != nil || !created {
		t.Fatalf("cannot seed receipt = %+v created=%t: %v", receipt, created, err)
	}
	lot, created, err := receiveStockLotBeforeNutrientSearch(ctx, store, account, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created {
		t.Fatalf("cannot seed lot = %+v created=%t: %v", lot, created, err)
	}
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	explicit := CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 180, StockDebit: &debit}
	confirmed, err := store.Create(ctx, account, "original-stock-debit", explicit)
	if err != nil {
		t.Fatal(err)
	}
	deferred := CreateMeal{Name: "Test meal deferred", Date: "2026-11-24", Grams: 180, StockDebitPendingReason: new("lot_unknown")}
	pending, err := store.Create(ctx, account, "original-pending-debit", deferred)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotBeforePreparedPortions(t, pool, account)

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, counts int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM inventory_counts)`).Scan(&version, &counts)
	if err != nil || version != latestNutritionTestSchema || counts != 0 {
		t.Fatalf("upgrade yielded version=%d counts=%d: %v", version, counts, err)
	}
	saved, err := store.Receipt(ctx, account, receipt.ID)
	if err != nil || !reflect.DeepEqual(receipt, saved) {
		t.Fatalf("v12 receipt changed from %+v to %+v: %v", receipt, saved, err)
	}
	state, err := store.MealStockDebit(ctx, account, confirmed.ID)
	if err != nil || state.Status != "completed" || state.Debit == nil || *state.Debit != debit {
		t.Fatalf("v12 completed debit changed: %+v: %v", state, err)
	}
	state, err = store.MealStockDebit(ctx, account, pending.ID)
	if err != nil || state.Status != "pending" || state.Reason != "lot_unknown" || state.Debit != nil {
		t.Fatalf("v12 pending debit changed: %+v: %v", state, err)
	}
	replay, err := store.Create(ctx, account, "original-pending-debit", deferred)
	if err != nil || !reflect.DeepEqual(replay, pending) {
		t.Fatalf("v12 pending command replay changed from %+v to %+v: %v", pending, replay, err)
	}
	state, err = store.CompleteStockDebit(ctx, account, pending.ID, debit)
	if err != nil || state.Status != "completed" || state.Debit == nil || *state.Debit != debit {
		t.Fatalf("v12 pending debit could not be completed: %+v: %v", state, err)
	}
	updated, err := store.StockLot(ctx, account, lot.ID)
	if err != nil || updated.ReceivedQuantityMilli != 2000 || updated.RemainingQuantityMilli != 0 {
		t.Fatalf("v12 lot after completing old pending debit = %+v: %v", updated, err)
	}
	after, err := store.Snapshot(ctx, account)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("v12 meal snapshot changed from %+v to %+v: %v", before, after, err)
	}
}

func TestUpgradeCurrentInventoryFromVersionThirteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 13)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	receipt := f.receiptBeforeNutrientSearch(inventoryOwner, "Яйца", "piece", 4000, at.Add(-time.Hour))
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, receipt, at)
	count := f.count("Яйца", 3000, at)
	input := CreateMeal{
		Name: "Тестовая порция", Date: "2026-11-24", Grams: 180,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 500, QuantityUnit: "piece"},
	}
	meal, err := store.Create(ctx, inventoryOwner, "meal-before-upgrade", input)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotBeforePreparedPortions(t, pool, inventoryOwner)
	beforeLot, err := readStockLot(pool.QueryRow(ctx, `SELECT `+historicalReceiptStockLotColumns+` FROM inventory_lots
		WHERE account_id=$1 AND id=$2`, inventoryOwner, lot.ID))
	if err != nil || beforeLot.RemainingQuantityMilli != 3500 {
		t.Fatalf("unexpected v13 balance: %+v: %v", beforeLot, err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, adjustments int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM inventory_lot_adjustments)`).Scan(&version, &adjustments)
	if err != nil || version != latestNutritionTestSchema || adjustments != 0 {
		t.Fatalf("upgrade yielded version=%d adjustments=%d: %v", version, adjustments, err)
	}
	actualReceipt, err := store.Receipt(ctx, inventoryOwner, receipt.ID)
	if err != nil || !reflect.DeepEqual(actualReceipt, receipt) {
		t.Fatalf("v13 receipt changed from %+v to %+v: %v", receipt, actualReceipt, err)
	}
	actualCount, err := store.LatestStockCount(ctx, inventoryOwner, count.Name, count.QuantityUnit)
	if err != nil || actualCount != count {
		t.Fatalf("v13 count changed from %+v to %+v: %v", count, actualCount, err)
	}
	replay, err := store.Create(ctx, inventoryOwner, "meal-before-upgrade", input)
	if err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("v13 meal replay changed from %+v to %+v: %v", meal, replay, err)
	}
	actualLot, err := store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || actualLot != beforeLot {
		t.Fatalf("v13 lot changed from %+v to %+v: %v", beforeLot, actualLot, err)
	}
	after, err := store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("v13 snapshot changed from %+v to %+v: %v", before, after, err)
	}
	f.expectInventory(count.Name, count.QuantityUnit, "calculated", 2500, 3000, &count)
}

func TestUpgradePreparedBatchesFromVersionFourteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 14)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	countedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	const name = "Тестовые яйца"
	receipt := f.receiptBeforeNutrientSearch(inventoryOwner, name, "piece", 5000, countedAt.Add(-time.Hour))
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, receipt, countedAt)
	count := f.count(name, 5000, countedAt)
	f.spend(lot, "preexisting-adjustment", 750)
	f.consume(lot, "preexisting-meal", 250)
	before := snapshotMigrationData(t, pool)
	beforeMeals := snapshotBeforePreparedPortions(t, pool, inventoryOwner)

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, batches, ingredients int
	err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM prepared_batches), (SELECT count(*) FROM prepared_batch_ingredients)`).Scan(&version, &batches, &ingredients)
	if err != nil || version != latestNutritionTestSchema || batches != 0 || ingredients != 0 {
		t.Fatalf("upgrade yielded version=%d batches=%d ingredients=%d: %v", version, batches, ingredients, err)
	}
	upgraded := snapshotMigrationData(t, pool)
	snapshotLegacyDebitsAfterTimingUpgrade(t, pool, upgraded)
	expectRecoverySnapshot(t, before, upgraded, "meals")
	upgradedMeals, err := store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(beforeMeals, upgradedMeals) {
		t.Fatalf("legacy meals changed after adding the prepared portion fields: %+v: %v", upgradedMeals, err)
	}
	expectPreparedLotBalance(t, store, lot, 4000)
	f.expectInventory(name, "piece", "calculated", 4000, 4250, &count)

	batch, err := store.CreatePreparedBatch(ctx, inventoryOwner, "new-preparation", CreatePreparedBatch{
		Name: "Тестовое блюдо", Ingredients: []StockDebit{{LotID: lot.ID, QuantityMilli: 500, QuantityUnit: "piece"}},
	})
	if err != nil || batch.ID == "" {
		t.Fatalf("preparation after upgrade = %+v: %v", batch, err)
	}
	expectPreparedLotBalance(t, store, lot, 3500)
	f.expectInventory(name, "piece", "calculated", 3500, 3750, &count)
	afterPreparation := snapshotMigrationData(t, pool)
	snapshotLegacyDebitsAfterTimingUpgrade(t, pool, afterPreparation)
	expectRecoverySnapshot(t, upgraded, afterPreparation, "inventory_lots")
}

func TestUpgradePreparedPortionsFromVersionFifteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 15)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	purchasedAt := time.Now().UTC().Add(-time.Hour)
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, f.receiptBeforeNutrientSearch(inventoryOwner, "Тестовый ингредиент", "piece", 2000, purchasedAt), time.Time{})
	cook := CreatePreparedBatch{
		Name: "Тестовое блюдо", YieldGrams: new(1000),
		Ingredients: []StockDebit{{LotID: lot.ID, QuantityMilli: 500, QuantityUnit: "piece"}},
	}
	batch, err := store.CreatePreparedBatch(ctx, inventoryOwner, "original-batch", cook)
	if err != nil {
		t.Fatal(err)
	}
	input := CreateMeal{
		Name: "Тестовая порция", Date: "2026-11-24", Grams: 180, ProteinMgPer100g: new(7500),
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 500, QuantityUnit: "piece"},
	}
	meal, err := store.Create(ctx, inventoryOwner, "original-weight-meal", input)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotBeforePreparedPortions(t, pool, inventoryOwner)
	tablesBefore := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("prepared portion migration version = %d: %v", version, err)
	}
	got, err := store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(got, before) {
		t.Fatalf("v15 snapshot changed from %+v to %+v: %v", before, got, err)
	}
	// v16 adds only nullable prepared fields to the original meals.
	afterUpgrade := snapshotMigrationData(t, pool)
	snapshotLegacyDebitsAfterTimingUpgrade(t, pool, afterUpgrade)
	expectRecoverySnapshot(t, tablesBefore, afterUpgrade, "meals")
	replay, err := store.Create(ctx, inventoryOwner, "original-weight-meal", input)
	if err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("v15 meal replay changed from %+v to %+v: %v", meal, replay, err)
	}
	batchReplay, err := store.CreatePreparedBatch(ctx, inventoryOwner, "original-batch", cook)
	if err != nil || !reflect.DeepEqual(batchReplay, batch) {
		t.Fatalf("v15 batch replay changed from %+v to %+v: %v", batch, batchReplay, err)
	}
	corrected, err := store.Correct(ctx, inventoryOwner, "correct-original-weight-meal", meal.ID, CorrectPortion{Revision: meal.Revision, Grams: 100})
	if err != nil || corrected.Grams != 100 || corrected.ProteinMg == nil || *corrected.ProteinMg != 7500 || corrected.PreparedPortion != nil {
		t.Fatalf("v15 meal could not be corrected: %+v: %v", corrected, err)
	}
	portion, err := store.CreatePreparedPortion(ctx, inventoryOwner, "new-fraction", batch.ID, CreatePreparedPortion{
		Date: meal.Date, Basis: "whole", Fraction: PreparedBatchFraction{Numerator: 1, Denominator: 4},
	})
	if err != nil || portion.Grams != 250 || portion.PreparedPortion == nil {
		t.Fatalf("v15 batch could not supply a portion: %+v: %v", portion, err)
	}
	expectPreparedLotBalance(t, store, lot, 1000)
}

func TestUpgradeHouseholdPortionsFromVersionSixteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 16)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, f.receiptBeforeNutrientSearch(inventoryOwner, "Тестовый ингредиент", "piece", 2000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, &f, "batch-before-household", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"})
	portionInput := testPortion("whole", 1, 4)
	part, err := store.apply(ctx, inventoryOwner, "portion-before-household", "create_prepared_portion/"+batch.ID,
		portionInput, syncUpsert, func(tx pgx.Tx) (Meal, error) {
			if err := updatePreparedRemainder(ctx, tx, inventoryOwner, batch.ID, PreparedBatchFraction{Numerator: 3, Denominator: 4}); err != nil {
				return Meal{}, err
			}
			// The legacy recipe had no linked products, so it saved an unknown protein.
			return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
				(account_id,name,event_date,prepared_batch_id,prepared_fraction_numerator,prepared_fraction_denominator)
				VALUES ($1,$2,$3::text::date,$4,1,4) RETURNING `+newPreparedMealColumns,
				inventoryOwner, batch.Name, portionInput.Date, batch.ID))
		})
	if err != nil {
		t.Fatal(err)
	}
	ordinaryInput := CreateMeal{
		Name: "Тестовая еда", Date: testPreparedDate, Grams: 180, ProteinMgPer100g: new(7500),
	}
	ordinary, err := store.Create(ctx, inventoryOwner, "weight-before-household", ordinaryInput)
	if err != nil {
		t.Fatal(err)
	}
	olderHistory, err := store.Changes(ctx, inventoryOwner, 0, 10)
	if err != nil || len(olderHistory.Changes) != 2 {
		t.Fatalf("v16 change stream = %+v: %v", olderHistory, err)
	}
	olderTables := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("household portion migration version = %d: %v", version, err)
	}
	expectRecoverySnapshot(t, olderTables, snapshotMigrationData(t, pool), "meals")
	updatedHistory, err := store.Changes(ctx, inventoryOwner, 0, 10)
	if err != nil || !reflect.DeepEqual(updatedHistory, olderHistory) {
		t.Fatalf("v16 change stream changed from %+v to %+v: %v", olderHistory, updatedHistory, err)
	}
	for _, want := range []Meal{ordinary, part} {
		got, err := store.Meal(ctx, inventoryOwner, want.ID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("v16 meal changed from %+v to %+v: %v", want, got, err)
		}
	}
	replay, err := store.Create(ctx, inventoryOwner, "weight-before-household", ordinaryInput)
	if err != nil || !reflect.DeepEqual(replay, ordinary) {
		t.Fatalf("v16 weight replay changed from %+v to %+v: %v", ordinary, replay, err)
	}
	partReplay, err := store.CreatePreparedPortion(ctx, inventoryOwner, "portion-before-household", batch.ID, portionInput)
	if err != nil || !reflect.DeepEqual(partReplay, part) {
		t.Fatalf("v16 prepared replay changed from %+v to %+v: %v", part, partReplay, err)
	}
	expectPreparedRemainder(t, &f, batch, 3, 4)
	expectPreparedLotBalance(t, store, lot, 1000)
	expectHouseholdSummary(t, &f, 2, 1, new(int64(13500)), nil)
	household := createTestHouseholdMeal(t, &f, "new-household", testHouseholdMeal("pinch", "Щепотка", 1000, 1000, nil, nil))
	if household.HouseholdPortion.MassStatus != "unknown" {
		t.Fatalf("household meal after update = %+v", household)
	}
	expectHouseholdSummary(t, &f, 3, 1, new(int64(13500)), nil)
}

func TestUpgradePackageReadingsFromVersionSeventeen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 17)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	composition := prepareCompositionBeforeNutrientSearch(t, &f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	householdInput := testHouseholdMeal("cube", "один кубик", 1000, 1000, testHouseholdEvidence("packaging", "Измерил упаковку", 5000, 5000), nil)
	householdInput.CompositionVersionID = &composition.ID
	household := createTestHouseholdMeal(t, &f, "household-before-reading", householdInput)
	before := snapshotMigrationData(t, pool)

	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, count int
	err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM product_package_readings)`).Scan(&version, &count)
	if err != nil || version != latestNutritionTestSchema || count != 0 {
		t.Fatalf("package reading migration: version=%d count=%d: %v", version, count, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	if replay := createTestHouseholdMeal(t, &f, "household-before-reading", householdInput); !reflect.DeepEqual(replay, household) {
		t.Fatalf("v17 household response changed: %+v", replay)
	}
	input := testPackageReading()
	input.CompositionVersionID = &composition.ID
	if reading, err := store.RecordPackageReading(ctx, inventoryOwner, "new-reading", product.ID, input); err != nil || reading.ID == "" {
		t.Fatalf("new package reading after upgrade = %+v: %v", reading, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
}

func TestUpgradeNutrientSearchFromVersionEighteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 18)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	composition := prepareCompositionBeforeNutrientSearch(t, &f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	input := CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []ReceiptItem{{Name: product.Name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: &identity}},
	}
	receipt, created, err := createReceiptBeforeNutrientSearch(ctx, store, inventoryOwner, input)
	if err != nil || !created || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
		t.Fatalf("legacy receipt = %+v created=%t: %v", receipt, created, err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, jobs int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		(SELECT count(*) FROM product_nutrient_searches)`).Scan(&version, &jobs)
	if err != nil || version != latestNutritionTestSchema || jobs != 0 {
		t.Fatalf("v18 migration yielded version=%d jobs=%d: %v", version, jobs, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))

	replay, created, err := store.CreateReceipt(ctx, inventoryOwner, input)
	if err != nil || created || !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("legacy receipt replay changed: %+v created=%t: %v", replay, created, err)
	}
	if _, err := store.NutrientSearch(ctx, inventoryOwner, product.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("legacy replay backfilled a search: %v", err)
	}
	if _, created, err := store.ReceiveStockLot(ctx, inventoryOwner, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1}); err != nil || !created {
		t.Fatalf("legacy receipt confirmation created=%t: %v", created, err)
	}
	if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || !processed {
		t.Fatalf("confirmation search processed=%t: %v", processed, err)
	}
	search, err := store.NutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil || search.Status != "found" || search.CompositionVersionID == nil || *search.CompositionVersionID != composition.ID {
		t.Fatalf("legacy receipt confirmation did not find the saved composition: %+v: %v", search, err)
	}
}

func TestUpgradeExternalNutrientSearchFromVersionNineteen(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 19)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	pendingIdentity := searchTestIdentity("Тестовый новый продукт")
	pendingIdentity.GTIN = "5901234123457"
	pendingProduct := createReadingTestProduct(t, &f, inventoryOwner, pendingIdentity)
	composition := prepareCompositionBeforeNutrientSearch(t, &f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	var foundID, pendingID string
	err := pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches
		(account_id, product_id, status, queued_at, updated_at, composition_version_id)
		VALUES ($1,$2,'found',$3,$3,$4) RETURNING id::text`, inventoryOwner, product.ID, at, composition.ID).Scan(&foundID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches
		(account_id, product_id, priority, queued_at, updated_at) VALUES ($1,$2,true,$3,$3)
		RETURNING id::text`, inventoryOwner, pendingProduct.ID, at).Scan(&pendingID)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, jobs, claims int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		count(*)::integer, count(claim_token)::integer FROM product_nutrient_searches`).Scan(&version, &jobs, &claims)
	if err != nil || version != latestNutritionTestSchema || jobs != 2 || claims != 0 {
		t.Fatalf("v19 migration version=%d jobs=%d claims=%d: %v", version, jobs, claims, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	found := requireSearch(t, store, inventoryOwner, product.ID, "found")
	if found.ID != foundID || found.CompositionVersionID == nil || *found.CompositionVersionID != composition.ID ||
		found.ExternalResult != nil || !found.UpdatedAt.Equal(at) {
		t.Fatalf("old local result changed on migration: %+v", found)
	}
	pending := requireSearch(t, store, inventoryOwner, pendingProduct.ID, "queued")
	if pending.ID != pendingID || !pending.Priority || pending.ExternalResult != nil || !pending.QueuedAt.Equal(at) {
		t.Fatalf("old queued job changed on migration: %+v", pending)
	}
	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("fiber", 1000)), nil
	}}
	requireExternalSearchProcessed(t, store, source, true)
	if newResult := requireSearch(t, store, inventoryOwner, pendingProduct.ID, "found"); newResult.ID != pendingID || newResult.ExternalResult == nil {
		t.Fatalf("v19 queued job did not finish after update: %+v", newResult)
	}
	if same := requireSearch(t, store, inventoryOwner, product.ID, "found"); !reflect.DeepEqual(same, found) {
		t.Fatalf("processing other job changed legacy found: %+v", same)
	}
	requireExternalSearchProcessed(t, store, source, false)
}

func TestUpgradeManualStockPurchaseFromVersionTwenty(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 20)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	receipt := f.receiptBeforeNutrientSearch(inventoryOwner, "Какао", "g", 200_000, at)
	purchase := f.receiveBeforeNutrientSearch(inventoryOwner, receipt, time.Time{})
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ('issuer','subject',$1)`, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write)
		VALUES ('issuer','existing','subject',$1,'resource',true,false)`, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	got, err := store.StockLot(ctx, inventoryOwner, purchase.ID)
	if err != nil || !reflect.DeepEqual(got, purchase) {
		t.Fatalf("migrated receipt lot = %+v: %v, expected %+v", got, err, purchase)
	}

	var version int
	var canRead, canWrite, canInventoryWrite bool
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations), can_read, can_write, can_inventory_write
		FROM mcp_grants WHERE issuer='issuer' AND client_id='existing'`).Scan(&version, &canRead, &canWrite, &canInventoryWrite)
	if err != nil || version != latestNutritionTestSchema || !canRead || canWrite || canInventoryWrite {
		t.Fatalf("v20 migration version=%d grant=(%t,%t,%t): %v", version, canRead, canWrite, canInventoryWrite, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mcp_grants (issuer, client_id, subject, account_id, resource, can_read, can_write, can_inventory_write)
		VALUES ('issuer','new','subject',$1,'resource',false,false,true)`, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	product := manualPurchaseProduct()
	product.Name = "Какао"
	input := manualPurchaseInput(&product, at)
	input.QuantityMilli, input.QuantityUnit = 100_000, "g"
	manual := requireManualPurchase(t, &f, "buy-after-upgrade", input)
	f.expectInventory(product.Name, "g", "calculated", 300_000, 300_000, nil)
	_, err = pool.Exec(ctx, `UPDATE inventory_lots SET receipt_id=$2, item_position=1 WHERE id=$1`, manual.ID, receipt.ID)
	var dbError *pgconn.PgError
	if !errors.As(err, &dbError) || dbError.ConstraintName != "inventory_lots_one_source" {
		t.Fatalf("storing lot with both sources = %v", err)
	}
}

func TestUpgradeNutrientSearchRetriesFromVersionTwentyOne(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
		manualStockPurchasesSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 21)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	identity := testPackageIdentity()
	previous := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	inFlight := createReadingTestProduct(t, &f, inventoryOwner, searchTestIdentity("Другая фасовка"))
	unavailable := ExternalNutrientResult{Source: "open_food_facts", Status: "unavailable"}
	var beforeID, activeToken string
	err := pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id, status, external_result)
		VALUES ($1,$2,'no_local_evidence',$3::jsonb) RETURNING id::text`,
		inventoryOwner, previous.ID, unavailable).Scan(&beforeID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id, claim_token, claim_until)
		VALUES ($1,$2,gen_random_uuid(),statement_timestamp()+interval '1 hour') RETURNING claim_token::text`,
		inventoryOwner, inFlight.ID).Scan(&activeToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	existing := requireSearch(t, store, inventoryOwner, previous.ID, "no_local_evidence")
	if existing.ID != beforeID || existing.NextAttemptAt != nil || len(existing.MissingNutrientCodes) != 0 ||
		!reflect.DeepEqual(existing.ExternalResult, &unavailable) {
		t.Fatalf("migration changed existing terminal job: %+v", existing)
	}

	var version, retries int
	var afterToken string
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations), COALESCE((
		SELECT automatic_retry_count FROM product_nutrient_search_source_attempts a WHERE a.search_id=j.id AND a.source='open_food_facts'
	),0), claim_token::text FROM product_nutrient_searches j WHERE account_id=$1 AND product_id=$2`, inventoryOwner, inFlight.ID).
		Scan(&version, &retries, &afterToken)
	if err != nil || version != latestNutritionTestSchema || retries != 0 || afterToken != activeToken {
		t.Fatalf("v21 migration version=%d attempts=%d claim=%q: %v", version, retries, afterToken, err)
	}
	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("migration scheduled a terminal job or stole an active lease")
		return ExternalNutrientResult{}, nil
	}}
	requireExternalSearchProcessed(t, store, source, false)
}

func TestUpgradeNutrientSourceAttemptsFromVersionTwentyTwo(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
		manualStockPurchasesSchema, nutrientSearchRetriesSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 22)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, pool: pool, store: store}
	identity := testPackageIdentity()
	failed := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	resolved := createReadingTestProduct(t, &f, inventoryOwner, searchTestIdentity("Другой продукт"))
	unavailable := ExternalNutrientResult{Source: openFoodFactsSource, Status: "unavailable"}
	found := testExternalFound(testExternalCandidate("fiber", 0))
	found.Source = openFoodFactsSource
	var failedID, foundID, claimToken string
	var nextAttempt time.Time
	err := pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches (
		account_id, product_id, status, external_result, automatic_retry_count, next_attempt_at, missing_nutrient_codes,
		claim_token, claim_until
	) VALUES ($1,$2,'no_local_evidence',$3::jsonb,1,statement_timestamp()+interval '1 hour',ARRAY['fiber'],
		gen_random_uuid(),statement_timestamp()+interval '1 minute')
	RETURNING id::text, next_attempt_at, claim_token::text`, inventoryOwner, failed.ID, unavailable).
		Scan(&failedID, &nextAttempt, &claimToken)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id, status, external_result)
		VALUES ($1,$2,'found',$3::jsonb) RETURNING id::text`, inventoryOwner, resolved.ID, found).Scan(&foundID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version, retryCount int
	var privateResult ExternalNutrientResult
	var privateDue time.Time
	var actualToken string
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations), a.automatic_retry_count,
		a.result, a.next_attempt_at, j.claim_token::text
		FROM product_nutrient_searches j JOIN product_nutrient_search_source_attempts a ON a.search_id=j.id
		WHERE j.id=$1 AND a.source=$2`, failedID, openFoodFactsSource).
		Scan(&version, &retryCount, &privateResult, &privateDue, &actualToken)
	if err != nil || version != latestNutritionTestSchema || retryCount != 1 || !reflect.DeepEqual(privateResult, unavailable) ||
		!privateDue.Equal(nextAttempt) || actualToken != claimToken {
		t.Fatalf("v22 state not transferred: version=%d retries=%d result=%+v due=%s lease=%q: %v", version, retryCount, privateResult, privateDue, actualToken, err)
	}
	if job := requireSearch(t, store, inventoryOwner, failed.ID, "no_local_evidence"); job.ID != failedID ||
		job.NextAttemptAt == nil || !job.NextAttemptAt.Equal(nextAttempt) || !reflect.DeepEqual(job.MissingNutrientCodes, []string{"fiber"}) {
		t.Fatalf("migration changed active cooldown: %+v", job)
	}
	if job := requireSearch(t, store, inventoryOwner, resolved.ID, "found"); job.ID != foundID || job.NextAttemptAt != nil ||
		!reflect.DeepEqual(job.ExternalResult, &found) || len(job.ExternalResults) != 0 {
		t.Fatalf("migration changed previous OFF response: %+v", job)
	}
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("migration advanced an active lease or requeued a terminal row")
		return ExternalNutrientResult{}, nil
	}}
	requireExternalSearchProcessed(t, store, off, false)
	advanceNutrientSourceDue(t, &f, failedID, openFoodFactsSource)
	requireExternalSearchProcessed(t, store, off, false)
	if _, err := pool.Exec(ctx, `UPDATE product_nutrient_searches SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, failedID); err != nil {
		t.Fatal(err)
	}
	off.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}
	requireExternalSearchProcessed(t, store, off, true)
	requireRetryCount(t, &f, failedID, 2)
	if job := requireSearch(t, store, inventoryOwner, failed.ID, "no_local_evidence"); !hasNutrientRetryDelay(job, 5*time.Minute) {
		t.Fatalf("migrated attempt lost its retry counter: %+v", job)
	}
}

func TestUpgradeMealProteinEstimatesFromVersionTwentyThree(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	for _, schema := range []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
		productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
		pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
		householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
		manualStockPurchasesSchema, nutrientSearchRetriesSchema, nutrientSourceAttemptsSchema,
		`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		 INSERT INTO schema_migrations (version) SELECT generate_series(1, 23)`,
	} {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, &f, inventoryOwner, &identity)
	first := prepareCompositionBeforeNutrientSearch(t, &f, product, productProteinPoint(5000, "g"))
	oldInput := CreateMeal{Name: "Legacy weight", Date: testPreparedDate, Grams: 50, CompositionVersionID: &first.ID}
	old, err := store.Create(ctx, inventoryOwner, "legacy-weight", oldInput)
	if err != nil {
		t.Fatal(err)
	}
	householdInput := testHouseholdMeal("cube", "Один кубик", 1000, 1000,
		testHouseholdEvidence("packaging", "Масса указана на этикетке", 5000, 5000), nil)
	householdInput.CompositionVersionID = &first.ID
	oldHousehold := createTestHouseholdMeal(t, &f, "legacy-household", householdInput)
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("v23 migrated to version %d: %v", version, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	migrated, err := store.Snapshot(ctx, inventoryOwner)
	if err != nil || migrated.Cursor != 2 || len(migrated.Meals) != 2 {
		t.Fatalf("migrated snapshot = %+v: %v", migrated, err)
	}
	confirmation, err := store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "confirm-after-migration", ProductCompositionInput{
		SourceURL: "https://example.test/new-label", Nutrients: []ProductNutrientInput{productProteinPoint(9000, "g")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if same, err := store.Snapshot(ctx, inventoryOwner); err != nil || !reflect.DeepEqual(same, migrated) {
		t.Fatalf("new source rewrote v23 pinned meals: %+v: %v", same, err)
	}
	replay, err := store.Create(ctx, inventoryOwner, "legacy-weight", oldInput)
	if err != nil || !reflect.DeepEqual(replay, old) {
		t.Fatalf("v23 measured replay changed from %+v to %+v: %v", old, replay, err)
	}
	householdReplay := createTestHouseholdMeal(t, &f, "legacy-household", householdInput)
	if !reflect.DeepEqual(householdReplay, oldHousehold) {
		t.Fatalf("v23 household replay changed from %+v to %+v", oldHousehold, householdReplay)
	}
	linked := CreateMeal{Name: "Product after migration", Date: testPreparedDate, Grams: 50, ProductID: &product.ID}
	created, err := store.Create(ctx, inventoryOwner, "new-product-link", linked)
	if err != nil || created.CompositionVersionID == nil || *created.CompositionVersionID != confirmation.ID ||
		created.ProteinMg == nil || *created.ProteinMg != 4500 {
		t.Fatalf("fresh link after migration = %+v: %v", created, err)
	}
}

func TestUpgradeFromInitialSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openNutritionTestPool(t, ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(initialSchema)
	exec(`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		INSERT INTO schema_migrations (version) VALUES (1)`)
	store := NewStore(pool)
	const account = "existing-owner"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	protein := 12500
	input := CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 56, ProteinMgPer100g: &protein}
	// Seed the schema the old binary actually used, including its saved command.
	original := Meal{Name: input.Name, Date: input.Date, Grams: input.Grams, ProteinMgPer100g: &protein, Revision: 1}
	portionProtein := 7000
	original.ProteinMg = &portionProtein
	err := pool.QueryRow(ctx, `INSERT INTO meals (account_id, name, event_date, grams, protein_mg_per_100g)
		VALUES ($1, $2, $3::text::date, $4, $5) RETURNING id::text, recorded_at`,
		account, input.Name, input.Date, input.Grams, input.ProteinMgPer100g).Scan(&original.ID, &original.RecordedAt)
	if err != nil {
		t.Fatal(err)
	}
	original.RecordedAt = original.RecordedAt.UTC()
	fingerprint := sha256.Sum256([]byte("create_meal\n" + `{"name":"Test meal","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}`))
	representation := fmt.Sprintf(`{"id":%q,"name":"Test meal","date":"2026-11-24","recorded_at":%q,"grams":56,"protein_mg_per_100g":12500,"protein_mg":7000,"revision":1}`,
		original.ID, original.RecordedAt.Format(time.RFC3339Nano))
	if _, err := pool.Exec(ctx, `INSERT INTO meal_revisions (account_id, meal_id, revision, snapshot)
		VALUES ($1, $2, 1, $3)`, account, original.ID, representation); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO meal_operations (account_id, operation_id, fingerprint, response)
		VALUES ($1, 'first', $2, $3)`, account, fingerprint[:], representation); err != nil {
		t.Fatal(err)
	}

	// Fail at the last statement group of v2, after it created other tables.
	exec(`CREATE TABLE account_sessions (test_clash boolean)`)
	if err := store.Migrate(ctx); err == nil {
		t.Fatal("expected migration to fail")
	}
	var version int
	var identityTableExists, challengeTableExists bool
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		to_regclass('account_identities') IS NOT NULL, to_regclass('login_challenges') IS NOT NULL`).
		Scan(&version, &identityTableExists, &challengeTableExists)
	if err != nil || version != 1 || identityTableExists || challengeTableExists {
		t.Fatalf("partial migration: version=%d identities=%t challenges=%t error=%v",
			version, identityTableExists, challengeTableExists, err)
	}
	exec(`DROP TABLE account_sessions`)

	exec(accountsSchema)
	exec(`INSERT INTO schema_migrations (version) VALUES (2);
		INSERT INTO account_sessions (token_hash, account_id, is_development, expires_at)
		VALUES (decode(repeat('01', 32), 'hex'), 'existing-owner', true, now() + interval '1 hour')`)

	// Fail v3 after the columns were added and check they were rolled back.
	exec(`CREATE TABLE meal_changes (test_clash boolean)`)
	if err := store.Migrate(ctx); err == nil {
		t.Fatal("expected sync migration to fail")
	}
	var changedColumns int
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		count(*) FROM information_schema.columns WHERE table_schema=current_schema()
		AND ((table_name='accounts' AND column_name='sync_cursor')
		OR (table_name='meals' AND column_name='deleted_at'))`).Scan(&version, &changedColumns)
	if err != nil || version != 2 || changedColumns != 0 {
		t.Fatalf("partial sync migration: version=%d new columns=%d error=%v", version, changedColumns, err)
	}
	exec(`DROP TABLE meal_changes`)

	results := make(chan error, 2)
	for range 2 {
		go func() { results <- store.Migrate(ctx) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	err = pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version)
	if err != nil || version != latestNutritionTestSchema {
		t.Fatalf("migration version = %d, want %d (error: %v)", version, latestNutritionTestSchema, err)
	}
	var grantCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM mcp_grants`).Scan(&grantCount)
	if err != nil || grantCount != 0 {
		t.Fatalf("existing accounts received unsolicited grants: count=%d error=%v", grantCount, err)
	}
	var sessionOwner string
	err = pool.QueryRow(ctx, `SELECT account_id FROM account_sessions WHERE token_hash=decode(repeat('01', 32), 'hex')`).Scan(&sessionOwner)
	if err != nil || sessionOwner != account {
		t.Fatalf("v2 session changed: owner=%q error=%v", sessionOwner, err)
	}
	replayed, err := store.Create(ctx, account, "first", input)
	if err != nil || !reflect.DeepEqual(replayed, original) {
		t.Fatalf("v1 command replay changed: result=%+v error=%v", replayed, err)
	}
	history, err := store.History(ctx, account, original.ID)
	if err != nil || len(history) != 1 || !reflect.DeepEqual(history[0], original) {
		t.Fatalf("v1 meal history changed: history=%+v error=%v", history, err)
	}
	if _, err := store.Meal(ctx, "another-owner", original.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("v1 meal is available to another owner: %v", err)
	}
	snapshot, err := store.Snapshot(ctx, account)
	if err != nil || snapshot.Cursor != 0 || !reflect.DeepEqual(snapshot.Meals, []Meal{original}) {
		t.Fatalf("v1 meal missing from initial snapshot: snapshot=%+v error=%v", snapshot, err)
	}
	page, err := store.Changes(ctx, account, snapshot.Cursor, 1)
	if err != nil || page.Cursor != 0 || len(page.Changes) != 0 {
		t.Fatalf("v1 command replay added a sync event: page=%+v error=%v", page, err)
	}
}

func TestUpgradeStockMealTimingFromVersionTwentyNine(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 29)
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	const name = "Тестовая упаковка"
	at := time.Now().Add(-time.Hour)
	receipt := f.receiptBeforeNutrientSearch(inventoryOwner, name, "piece", 3000, at)
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, receipt, at)
	count := f.count(name, 3000, at)
	input := CreateMeal{
		Name: "Тестовая порция", Date: "2025-02-02", Grams: 135,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	}
	meal, err := store.Create(ctx, inventoryOwner, "legacy-debit", input)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.Create(ctx, inventoryOwner, "legacy-pending", CreateMeal{
		Name: "Тестовая порция", Date: input.Date, Grams: 90, StockDebitPendingReason: new("lot_unknown"),
	})
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("stock timing migration version = %d: %v", version, err)
	}
	after := snapshotMigrationData(t, pool)
	snapshotLegacyDebitsAfterTimingUpgrade(t, pool, after)
	var pendingRows string
	var unset bool
	err = pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(p) - ARRAY['proposed_lot_id','proposed_quantity_milli','time_count_id']
		ORDER BY account_id, meal_id)::text,
		bool_and(proposed_lot_id IS NULL AND proposed_quantity_milli IS NULL AND time_count_id IS NULL)
		FROM meal_pending_stock_debits p`).Scan(&pendingRows, &unset)
	if err != nil || !unset {
		t.Fatalf("legacy pending debit acquired a timing proposal: %v", err)
	}
	after["meal_pending_stock_debits"] = pendingRows
	expectRecoverySnapshot(t, before, after)
	replay, err := store.Create(ctx, inventoryOwner, "legacy-debit", input)
	if err != nil || !reflect.DeepEqual(replay, meal) {
		t.Fatalf("legacy receipt changed: %+v: %v", replay, err)
	}
	state, err := store.MealStockDebit(ctx, inventoryOwner, pending.ID)
	if err != nil || state.Status != "pending" || state.Reason != "lot_unknown" {
		t.Fatalf("legacy pending state changed: %+v: %v", state, err)
	}
	f.expectInventory(name, "piece", "calculated", 2000, 3000, &count)
}

func TestUpgradeFoodDayPreferencesFromVersionThirtySix(t *testing.T) {
	ctx := t.Context()
	store := NewStore(openNutritionTestPoolAtVersion(t, 36))
	const account, date = "historical-preferences-owner", "2026-12-04"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	meal, err := store.Create(ctx, account, "historical-meal", CreateMeal{Name: "Дата без времени", Date: date, Grams: 100})
	if err != nil {
		t.Fatal(err)
	}
	night, err := store.SetFoodDayNight(ctx, account, FoodDayNight{
		Date: date, StartsAt: new(foodDayTestTime(t, "2026-12-04T02:00:00Z")),
		WakesAt: new(foodDayTestTime(t, "2026-12-04T07:00:00Z")), TimeZone: new("UTC"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	preferences, err := store.GetFoodDayPreferences(ctx, account)
	if err != nil || preferences.TimeZone != nil || preferences.Bedtime != nil {
		t.Fatalf("migration chose preferences for an existing account: %+v, %v", preferences, err)
	}
	if got, err := store.GetFoodDayNight(ctx, account, date); err != nil || !reflect.DeepEqual(got, night) {
		t.Fatalf("migration changed confirmed night: %+v, %v", got, err)
	}
	if got, err := store.Meal(ctx, account, meal.ID); err != nil || !reflect.DeepEqual(got, meal) {
		t.Fatalf("migration changed recorded meal: %+v, %v", got, err)
	}
}

func TestUpgradeLotCompositionFrom42(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 42)
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	input := CreateMeal{Name: "Legacy snack", Date: testPreparedDate, Grams: 50}
	old, err := store.Create(ctx, inventoryOwner, "original", input)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	replay, err := store.Create(ctx, inventoryOwner, "original", input)
	if err != nil || !reflect.DeepEqual(old, replay) {
		t.Fatal(replay, err)
	}
	var source *string
	if err := pool.QueryRow(ctx, `SELECT source_lot_id::text FROM meals WHERE account_id=$1 AND id=$2`, inventoryOwner, old.ID).Scan(&source); err != nil || source != nil {
		t.Fatal(source, err)
	}
}
