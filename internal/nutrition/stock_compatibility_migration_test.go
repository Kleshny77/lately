package nutrition

import (
	"reflect"
	"testing"
	"time"
)

func TestUpgradeClosedStockPackageToComponentMeals(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 41)
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	at := time.Now().Add(-time.Hour)
	pack := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовая закрытая пачка", "piece", 5000, at), at)
	earlier := f.consume(pack, "eat-before-upgrade", 2000)
	const operation = "finish-before-upgrade"
	finished, created, err := store.FinishStockLot(ctx, inventoryOwner, operation, pack.ID)
	if err != nil || !created {
		t.Fatalf("seed closed lot: %+v, created=%t, err=%v", finished, created, err)
	}

	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != latestNutritionTestSchema {
		t.Fatalf("schema version = %d, want latest, err=%v", version, err)
	}
	live, err := store.StockLot(ctx, inventoryOwner, pack.ID)
	if err != nil || live.RemainingQuantityMilli != 0 || live.FinishedAt == nil || !live.FinishedAt.Equal(finished.FinishedAt) {
		t.Fatalf("migrated closed lot: %+v, err=%v", live, err)
	}
	replay, created, err := store.FinishStockLot(ctx, inventoryOwner, operation, pack.ID)
	if err != nil || created || !reflect.DeepEqual(replay, finished) {
		t.Fatalf("migrated finish receipt: %+v, created=%t, err=%v", replay, created, err)
	}

	fresh := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовая новая пачка", "g", 90000, at), at)
	mixed, err := store.CreateComponentStockMeal(ctx, inventoryOwner, "record-after-upgrade", CreateComponentStockMeal{
		Meal: CreateMeal{Name: "Тестовый приём после обновления", Date: "2026-11-24", Grams: 100},
		Components: []ComponentStockInput{
			{Name: "Новая пачка", Debit: &StockDebit{LotID: fresh.ID, QuantityMilli: 15000, QuantityUnit: "g"}, ExpectedRemainingMilli: new(int64(90000))},
			{Name: "Неизвестный вес"},
		},
	})
	if err != nil || len(mixed.Components) != 2 || mixed.Components[0].Status != ComponentStockCompleted ||
		mixed.Components[1].Status != ComponentStockPending {
		t.Fatalf("component write after migration: %+v, err=%v", mixed, err)
	}
	var events, entries int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM meal_changes WHERE account_id=$1),
		(SELECT count(*) FROM meals WHERE account_id=$1 AND id IN ($2,$3) AND deleted_at IS NULL)`,
		inventoryOwner, earlier.ID, mixed.Meal.ID).Scan(&events, &entries); err != nil || events != 2 || entries != 2 {
		t.Fatalf("migration and component write left events=%d, meals=%d, err=%v", events, entries, err)
	}
}
