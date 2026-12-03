package nutrition

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func expectPreparedLotBalance(t *testing.T, store *Store, lot StockLot, want int64) {
	t.Helper()
	saved, err := store.StockLot(t.Context(), inventoryOwner, lot.ID)
	if err != nil || saved.RemainingQuantityMilli != want {
		t.Fatalf("lot remaining = %d, want %d: %v", saved.RemainingQuantityMilli, want, err)
	}
}

func TestPreparedBatchDebitsIngredientsAndReplays(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	grain := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовая крупа", "piece", 1000, past.Add(-time.Hour)), past)
	milk := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовое молоко", "ml", 500_000, past.Add(-time.Hour)), past)
	count := f.count("Тестовая крупа", 1000, past)
	if _, err := f.store.Create(ctx, inventoryOwner, "prepare", CreateMeal{Name: "Тестовый приём", Date: "2026-11-24", Grams: 180}); err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryRehearsal(t, f.pool)

	ingredients := []StockDebit{{LotID: milk.ID, QuantityMilli: 250_000, QuantityUnit: "ml"}, {LotID: grain.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	input := CreatePreparedBatch{Name: "Тестовая каша", YieldGrams: new(500), Ingredients: ingredients}
	original, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "prepare", input)
	if err != nil || original.ID == "" || !original.PreparedAt.After(past) || original.Name != input.Name ||
		original.YieldGrams == nil || *original.YieldGrams != 500 ||
		original.RemainingFraction != (PreparedBatchFraction{Numerator: 1, Denominator: 1}) ||
		!reflect.DeepEqual(original.Ingredients, ingredients) {
		t.Fatalf("unexpected batch: %+v: %v", original, err)
	}
	read, err := f.store.PreparedBatch(ctx, inventoryOwner, strings.ToUpper(original.ID))
	if err != nil || !reflect.DeepEqual(read, original) {
		t.Fatalf("read batch = %+v, want %+v: %v", read, original, err)
	}
	if _, err := f.store.PreparedBatch(ctx, "other-owner", original.ID); !errors.Is(err, ErrPreparedBatchNotFound) {
		t.Fatalf("foreign prepared batch: %v", err)
	}
	for _, id := range []string{"ac287016-4f2b-4b15-8b44-80394af36c33", "bad-id"} {
		if _, err := f.store.PreparedBatch(ctx, inventoryOwner, id); !errors.Is(err, ErrPreparedBatchNotFound) {
			t.Fatalf("unknown prepared batch %q: %v", id, err)
		}
	}
	expectPreparedLotBalance(t, f.store, grain, 0)
	expectPreparedLotBalance(t, f.store, milk, 250_000)
	f.expectInventory("Тестовая крупа", "piece", "empty", 0, 0, &count)

	normalizedReplay := input
	normalizedReplay.Name = "  Тестовая каша\t"
	normalizedReplay.Ingredients = []StockDebit{
		{LotID: strings.ToUpper(milk.ID), QuantityMilli: 250_000, QuantityUnit: "ml"},
		{LotID: strings.ToUpper(grain.ID), QuantityMilli: 1000, QuantityUnit: "piece"},
	}
	if replay, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "prepare", normalizedReplay); err != nil || !reflect.DeepEqual(replay, original) {
		t.Fatalf("replay with depleted ingredient = %+v, want %+v: %v", replay, original, err)
	}
	changedOrder := input
	changedOrder.Ingredients = []StockDebit{ingredients[1], ingredients[0]}
	changedYield := input
	changedYield.YieldGrams = nil
	for _, changed := range []CreatePreparedBatch{changedOrder, changedYield} {
		if _, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "prepare", changed); !errors.Is(err, ErrOperationReuse) {
			t.Fatalf("modified key replay: %v", err)
		}
	}

	// A later mutation is outside this slice. Simulate it to keep POST tied to the initial outcome.
	if _, err := f.pool.Exec(ctx, `UPDATE prepared_batches SET remaining_denominator=2 WHERE account_id=$1 AND id=$2`,
		inventoryOwner, original.ID); err != nil {
		t.Fatal(err)
	}
	read, err = f.store.PreparedBatch(ctx, inventoryOwner, original.ID)
	if err != nil || read.RemainingFraction != (PreparedBatchFraction{Numerator: 1, Denominator: 2}) {
		t.Fatalf("GET did not read the changed remainder: %+v: %v", read, err)
	}
	if replay, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "prepare", input); err != nil || !reflect.DeepEqual(replay, original) {
		t.Fatalf("POST replay did not preserve the initial fraction: %+v: %v", replay, err)
	}
	withoutYield, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "unknown-yield", CreatePreparedBatch{
		Name: "Неизвестный выход", Ingredients: []StockDebit{{LotID: milk.ID, QuantityMilli: 1000, QuantityUnit: "ml"}},
	})
	if err != nil || withoutYield.YieldGrams != nil || withoutYield.RemainingFraction != (PreparedBatchFraction{Numerator: 1, Denominator: 1}) {
		t.Fatalf("unweighed batch = %+v: %v", withoutYield, err)
	}
	representation, err := json.Marshal(withoutYield)
	if err != nil || strings.Contains(string(representation), "yield_grams") {
		t.Fatalf("unweighed batch serialized incorrectly: %s: %v", representation, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool), "inventory_lots")
}

func TestPreparedBatchRollsBackAllIngredients(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	past := time.Now().Add(-time.Hour)
	first := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый первый", "g", 1000, past), time.Time{})
	second := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый второй", "ml", 1000, past), time.Time{})
	foreign := f.receive("other-owner", f.receipt("other-owner", "Тестовый чужой", "ml", 1000, past), time.Time{})
	before := snapshotRecoveryRehearsal(t, f.pool)
	validFirst := StockDebit{LotID: first.ID, QuantityMilli: 500, QuantityUnit: "g"}
	validSecond := StockDebit{LotID: second.ID, QuantityMilli: 500, QuantityUnit: "ml"}

	invalidIngredients := InvalidStockInput{Field: "ingredients"}
	for _, test := range []struct {
		input CreatePreparedBatch
		err   error
	}{
		{CreatePreparedBatch{Name: " ", Ingredients: []StockDebit{validFirst}}, InvalidStockInput{Field: "name"}},
		{CreatePreparedBatch{Name: "Тест", YieldGrams: new(0), Ingredients: []StockDebit{validFirst}}, InvalidStockInput{Field: "yield_grams"}},
		{CreatePreparedBatch{Name: "Тест", YieldGrams: new(100_001), Ingredients: []StockDebit{validFirst}}, InvalidStockInput{Field: "yield_grams"}},
		{CreatePreparedBatch{Name: "Тест"}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: make([]StockDebit, 101)}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: strings.ToUpper(first.ID), QuantityMilli: 500, QuantityUnit: "g"}}}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: "ac287016+4f2b-4b15-8b44-80394af36c33", QuantityMilli: 500, QuantityUnit: "ml"}}}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: second.ID, QuantityMilli: 0, QuantityUnit: "ml"}}}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: second.ID, QuantityMilli: 500, QuantityUnit: "kg"}}}, invalidIngredients},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: "ac287016-4f2b-4b15-8b44-80394af36c33", QuantityMilli: 500, QuantityUnit: "ml"}}}, ErrStockLotNotFound},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: foreign.ID, QuantityMilli: 500, QuantityUnit: "ml"}}}, ErrStockLotNotFound},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: second.ID, QuantityMilli: 500, QuantityUnit: "piece"}}}, ErrStockUnitMismatch},
		{CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, {LotID: second.ID, QuantityMilli: 1001, QuantityUnit: "ml"}}}, ErrInsufficientStock},
	} {
		batch, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "retry", test.input)
		if batch.ID != "" || !errors.Is(err, test.err) {
			t.Fatalf("invalid batch = %+v: got %v, want %v", batch, err, test.err)
		}
		expectPreparedLotBalance(t, f.store, first, 1000)
		expectPreparedLotBalance(t, f.store, second, 1000)
	}

	if _, err := f.pool.Exec(ctx, `ALTER TABLE prepared_batch_ingredients ADD CONSTRAINT reject_second_test_ingredient CHECK (position <> 2)`); err != nil {
		t.Fatal(err)
	}
	input := CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{validFirst, validSecond}}
	if batch, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "retry", input); batch.ID != "" || err == nil {
		t.Fatalf("failed ingredient insert accepted: %+v: %v", batch, err)
	}
	var batches, ingredients int
	err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM prepared_batches),
		(SELECT count(*) FROM prepared_batch_ingredients)`).Scan(&batches, &ingredients)
	if err != nil || batches != 0 || ingredients != 0 {
		t.Fatalf("rejecting a preparation left %d batches and %d ingredients: %v", batches, ingredients, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	if _, err := f.pool.Exec(ctx, `ALTER TABLE prepared_batch_ingredients DROP CONSTRAINT reject_second_test_ingredient`); err != nil {
		t.Fatal(err)
	}
	if batch, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "retry", input); batch.ID == "" || err != nil {
		t.Fatalf("corrected command did not work after errors: %+v: %v", batch, err)
	}
	expectPreparedLotBalance(t, f.store, first, 500)
	expectPreparedLotBalance(t, f.store, second, 500)
}

func TestConcurrentPreparedBatchesCannotOverspend(t *testing.T) {
	f := openInventoryFixture(t)
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовая мука", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	input := CreatePreparedBatch{Name: "Тест", Ingredients: []StockDebit{{LotID: lot.ID, QuantityMilli: 1500, QuantityUnit: "g"}}}
	type result struct {
		batch PreparedBatch
		err   error
	}
	results := make(chan result, 2)
	run := func(key string) {
		batch, err := f.store.CreatePreparedBatch(t.Context(), inventoryOwner, key, input)
		results <- result{batch, err}
	}
	go run("first")
	go run("second")
	one, two := <-results, <-results
	if one.err != nil {
		one, two = two, one
	}
	if one.err != nil || one.batch.ID == "" || two.batch.ID != "" || !errors.Is(two.err, ErrInsufficientStock) {
		t.Fatalf("concurrent distinct preparations: %+v and %+v", one, two)
	}
	expectPreparedLotBalance(t, f.store, lot, 500)

	lot = f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовая соль", "g", 1500, time.Now().Add(-time.Hour)), time.Time{})
	input.Ingredients[0].LotID = lot.ID
	go run("same")
	go run("same")
	one, two = <-results, <-results
	if one.err != nil || two.err != nil || one.batch.ID == "" || !reflect.DeepEqual(one.batch, two.batch) {
		t.Fatalf("concurrent preparation replay: %+v and %+v", one, two)
	}
	expectPreparedLotBalance(t, f.store, lot, 0)
}

func TestCurrentInventoryIncludesPreparationExactlyOnce(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	countedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	past := countedAt.Add(-time.Hour)
	const name = "Тестовые яйца"
	old := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 5000, past), countedAt)
	count := f.count(name, 5000, countedAt)
	prepare := func(key string, lot StockLot, amount int64) PreparedBatch {
		t.Helper()
		batch, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, key, CreatePreparedBatch{
			Name: "Тестовое блюдо", Ingredients: []StockDebit{{LotID: lot.ID, QuantityMilli: amount, QuantityUnit: "piece"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return batch
	}
	previous := prepare("already-counted-preparation", old, 350)
	if _, err := f.pool.Exec(ctx, `UPDATE prepared_batches SET prepared_at=$3 WHERE account_id=$1 AND id=$2`,
		inventoryOwner, previous.ID, countedAt); err != nil {
		t.Fatal(err)
	}
	f.expectInventory(name, "piece", "confirmed", 5000, 5000, &count)
	f.spend(old, "physical-first", 100)
	f.spend(old, "physical-second", 200)
	prepare("cooking-first", old, 250)
	prepare("cooking-second", old, 450)
	f.consume(old, "diary-once", 500)
	f.expectInventory(name, "piece", "calculated", 3500, 4000, &count)

	fresh := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 1000, countedAt.Add(time.Minute)), time.Time{})
	prepare("fresh-lot-preparation", fresh, 500)
	f.expectInventory(name, "piece", "calculated", 4000, 4500, &count)

	late := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 1500, past), time.Time{})
	prepare("uncertain-receipt-preparation", late, 300)
	f.expectInventory(name, "piece", "calculated", 3700, 5700, &count)
	explanation, err := f.store.ExplainCurrentStock(ctx, inventoryOwner, name, "piece")
	want := StockBalanceExplanation{
		Status: "calculated", Name: name, QuantityUnit: "piece",
		MinQuantityMilli: new("3700"), MaxQuantityMilli: new("5700"), RecipeAvailableMilli: new("3700"),
		LastCount: new(StockCountObservation(count)),
		Movements: []StockBalanceMovement{
			{Kind: "post_count_new_lot_balances", MinDeltaMilli: "500", MaxDeltaMilli: "500"},
			{Kind: "stock_adjustment", MinDeltaMilli: "-300", MaxDeltaMilli: "-300"},
			{Kind: "preparation", MinDeltaMilli: "-700", MaxDeltaMilli: "-700"},
			{Kind: "possible_meal_debit", MinDeltaMilli: "-500", MaxDeltaMilli: "0"},
			{Kind: "ambiguous_late_lot", MinDeltaMilli: "-300", MaxDeltaMilli: "1200"},
		},
	}
	if err != nil || !reflect.DeepEqual(explanation, want) {
		t.Fatalf("explanation = %+v, want %+v: %v", explanation, want, err)
	}
}
