package nutrition

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testPreparedDate = "2026-11-24"

func preparedTestBatch(t *testing.T, f *inventoryFixture, operation string, yieldGrams *int, ingredients ...StockDebit) PreparedBatch {
	t.Helper()
	batch, err := f.store.CreatePreparedBatch(t.Context(), inventoryOwner, operation, CreatePreparedBatch{
		Name: "Тестовое блюдо", YieldGrams: yieldGrams, Ingredients: ingredients,
	})
	if err != nil || batch.ID == "" {
		t.Fatalf("prepared batch = %+v: %v", batch, err)
	}
	return batch
}

func testPortion(basis string, numerator, denominator int64) CreatePreparedPortion {
	return CreatePreparedPortion{
		Date: testPreparedDate, Basis: basis, Fraction: PreparedBatchFraction{Numerator: numerator, Denominator: denominator},
	}
}

func recordTestPortion(t *testing.T, f *inventoryFixture, batch PreparedBatch, operation string, input CreatePreparedPortion) Meal {
	t.Helper()
	meal, err := f.store.CreatePreparedPortion(t.Context(), inventoryOwner, operation, batch.ID, input)
	if err != nil || meal.PreparedPortion == nil || meal.PreparedPortion.BatchID != batch.ID {
		t.Fatalf("prepared portion = %+v: %v", meal, err)
	}
	return meal
}

func expectPreparedRemainder(t *testing.T, f *inventoryFixture, batch PreparedBatch, numerator, denominator int64) {
	t.Helper()
	read, err := f.store.PreparedBatch(t.Context(), inventoryOwner, batch.ID)
	want := PreparedBatchFraction{Numerator: numerator, Denominator: denominator}
	if err != nil || read.RemainingFraction != want {
		t.Fatalf("remaining fraction = %+v, want %+v: %v", read.RemainingFraction, want, err)
	}
}

func TestPreparedPortionLifecycle(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	bought := time.Now().Add(-time.Hour)
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 2000, bought), time.Time{})
	batch := preparedTestBatch(t, f, "cook", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	one := recordTestPortion(t, f, batch, "one-fifth", testPortion("whole", 1, 5))
	two := recordTestPortion(t, f, batch, "half-remainder", testPortion("remaining", 1, 2))
	if one.PreparedPortion.Fraction != (PreparedBatchFraction{Numerator: 1, Denominator: 5}) ||
		two.PreparedPortion.Fraction != (PreparedBatchFraction{Numerator: 2, Denominator: 5}) ||
		one.Grams != 0 || one.ProteinMg != nil || one.Name != batch.Name || one.Date != testPreparedDate {
		t.Fatalf("unexpected portion values: %+v and %+v", one, two)
	}
	expectPreparedRemainder(t, f, batch, 2, 5)
	encoded, err := json.Marshal(one)
	if err != nil || strings.Contains(string(encoded), `"grams"`) {
		t.Fatalf("unweighed portion shape %s: %v", encoded, err)
	}
	replay, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "one-fifth", strings.ToUpper(batch.ID), testPortion("whole", 2, 10))
	if err != nil || !reflect.DeepEqual(replay, one) {
		t.Fatalf("equivalent repeated command: %+v: %v", replay, err)
	}
	if replay, err = f.store.CreatePreparedPortion(ctx, inventoryOwner, "half-remainder", batch.ID, testPortion("remaining", 2, 4)); err != nil || !reflect.DeepEqual(replay, two) {
		t.Fatalf("relative replay should use saved absolute fraction: %+v: %v", replay, err)
	}
	for _, input := range []CreatePreparedPortion{
		testPortion("remaining", 1, 5),
		{Date: "2026-11-23", Basis: "whole", Fraction: PreparedBatchFraction{Numerator: 1, Denominator: 5}},
	} {
		if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "one-fifth", batch.ID, input); !errors.Is(err, ErrOperationReuse) {
			t.Fatalf("changed prepared portion command: %v", err)
		}
	}
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "one-fifth", "ac287016-4f2b-4b15-8b44-80394af36c33",
		testPortion("whole", 1, 5)); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed prepared batch command: %v", err)
	}
	if _, err := f.store.Correct(ctx, inventoryOwner, "wrong-correction", one.ID, CorrectPortion{Grams: 100, Revision: 1}); !errors.Is(err, ErrPreparedPortionRequiresFraction) {
		t.Fatalf("prepared portion accepted a grams correction: %v", err)
	}
	loaded, err := f.store.Meal(ctx, inventoryOwner, two.ID)
	if err != nil || !reflect.DeepEqual(loaded, two) {
		t.Fatalf("stored relative portion = %+v: %v", loaded, err)
	}
	history, err := f.store.History(ctx, inventoryOwner, one.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{one}) {
		t.Fatalf("portion history = %+v: %v", history, err)
	}
	snapshot, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || snapshot.Cursor != 2 || len(snapshot.Meals) != 2 {
		t.Fatalf("portion snapshot = %+v: %v", snapshot, err)
	}
	changes, err := f.store.Changes(ctx, inventoryOwner, 0, 10)
	if err != nil || changes.Cursor != 2 || len(changes.Changes) != 2 ||
		!reflect.DeepEqual(changes.Changes[0].Meal, &one) || !reflect.DeepEqual(changes.Changes[1].Meal, &two) {
		t.Fatalf("portion sync events = %+v: %v", changes, err)
	}

	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes ADD CONSTRAINT reject_test_deletion CHECK (kind <> 'delete')"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete-first", one.ID, one.Revision); err == nil {
		t.Fatal("deletion unexpectedly succeeded when writing its sync event failed")
	}
	expectPreparedRemainder(t, f, batch, 2, 5)
	afterFailedDelete, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(snapshot, afterFailedDelete) {
		t.Fatalf("failed deletion changed meals or sync cursor: %+v: %v", afterFailedDelete, err)
	}
	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes DROP CONSTRAINT reject_test_deletion"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.store.Delete(ctx, inventoryOwner, "delete-first", one.ID, one.Revision); err != nil {
			t.Fatal(err)
		}
		expectPreparedRemainder(t, f, batch, 3, 5)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete-second", two.ID, two.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)
	expectPreparedLotBalance(t, f.store, lot, 1000)
	snapshot, err = f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || snapshot.Cursor != 4 || len(snapshot.Meals) != 0 {
		t.Fatalf("deletion snapshot = %+v: %v", snapshot, err)
	}
}

func TestPreparedPortionLimitsAndRollback(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, f, "cook", new(1), StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	for _, test := range []struct {
		input CreatePreparedPortion
		field string
	}{
		{CreatePreparedPortion{Date: "2026-02-30", Basis: "whole", Fraction: PreparedBatchFraction{Numerator: 1, Denominator: 3}}, "date"},
		{testPortion("invalid", 1, 3), "basis"},
		{testPortion("whole", 0, 1), "fraction"},
		{testPortion("whole", 1, 0), "fraction"},
		{testPortion("whole", 2, 1), "fraction"},
		{testPortion("whole", 1, maxPreparedFractionPart+1), "fraction"},
	} {
		meal, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "try", batch.ID, test.input)
		if meal.ID != "" || !errors.Is(err, InvalidStockInput{Field: test.field}) {
			t.Fatalf("invalid portion did not identify %q: %+v: %v", test.field, meal, err)
		}
	}
	if _, err := f.store.CreatePreparedPortion(ctx, "other-owner", "other", batch.ID, testPortion("whole", 1, 3)); !errors.Is(err, ErrPreparedBatchNotFound) {
		t.Fatalf("foreign batch: %v", err)
	}
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "missing", "ac287016-4f2b-4b15-8b44-80394af36c33",
		testPortion("whole", 1, 3)); !errors.Is(err, ErrPreparedBatchNotFound) {
		t.Fatalf("unknown batch: %v", err)
	}
	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes ADD CONSTRAINT reject_test_changes CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	if meal, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "try", batch.ID, testPortion("whole", 1, 3)); err == nil || meal.ID != "" {
		t.Fatalf("sync failure left a successful portion: %+v: %v", meal, err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)
	var meals, revisions, operations, changes, cursor int
	err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM meals), (SELECT count(*) FROM meal_revisions),
		(SELECT count(*) FROM meal_operations), (SELECT count(*) FROM meal_changes),
		(SELECT sync_cursor FROM accounts WHERE id=$1)`, inventoryOwner).Scan(&meals, &revisions, &operations, &changes, &cursor)
	if err != nil || meals+revisions+operations+changes+cursor != 0 {
		t.Fatalf("failed portion wrote meal=%d revision=%d operation=%d sync=%d cursor=%d: %v", meals, revisions, operations, changes, cursor, err)
	}
	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes DROP CONSTRAINT reject_test_changes"); err != nil {
		t.Fatal(err)
	}
	small := recordTestPortion(t, f, batch, "try", testPortion("whole", 1, 3))
	if small.Grams != 0 {
		t.Fatalf("portion rounds to zero grams: %+v", small)
	}
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "eat-rest", batch.ID, testPortion("whole", 3, 4)); !errors.Is(err, ErrInsufficientPreparedBatch) {
		t.Fatalf("oversized portion: %v", err)
	}
	last := recordTestPortion(t, f, batch, "eat-rest", testPortion("whole", 2, 3))
	if last.Grams != 1 {
		t.Fatalf("portion should round to 1 g: %+v", last)
	}
	expectPreparedRemainder(t, f, batch, 0, 1)
	replay := recordTestPortion(t, f, batch, "eat-rest", testPortion("whole", 2, 3))
	if !reflect.DeepEqual(replay, last) {
		t.Fatalf("exhausted batch replay = %+v, want %+v", replay, last)
	}
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "empty", batch.ID, testPortion("remaining", 1, 2)); !errors.Is(err, ErrInsufficientPreparedBatch) {
		t.Fatalf("relative portion from an empty batch: %v", err)
	}
}

func TestPreparedFractionLimitKeepsDeletionExact(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 4000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, f, "cook", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	first := recordTestPortion(t, f, batch, "small", testPortion("whole", 1, 100_000_001))
	second := recordTestPortion(t, f, batch, "cancel", testPortion("whole", 99_999_999, 200_000_002))
	expectPreparedRemainder(t, f, batch, 1, 2)
	// The immediate remainder after 1/100000003 would fit. The denominator
	// required if the first meal were later deleted would exceed the limit.
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "unrestorable", batch.ID, testPortion("whole", 1, 100_000_003)); !errors.Is(err, ErrPreparedFractionLimit) {
		t.Fatalf("unrestorable fraction: %v", err)
	}
	expectPreparedRemainder(t, f, batch, 1, 2)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-small", first.ID, first.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 100_000_003, 200_000_002)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-cancel", second.ID, second.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)

	later := recordTestPortion(t, f, batch, "large-denominator", testPortion("whole", 1, 100_000_001))
	if _, err := f.store.CreatePreparedPortion(ctx, inventoryOwner, "unsupported-product", batch.ID,
		testPortion("remaining", 1, 100_000_003)); !errors.Is(err, ErrPreparedFractionLimit) {
		t.Fatalf("unsupported exact fraction product: %v", err)
	}
	expectPreparedRemainder(t, f, batch, 100_000_000, 100_000_001)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-later", later.ID, later.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)
}

func TestConcurrentPreparedPortionsCannotOverspend(t *testing.T) {
	f := openInventoryFixture(t)
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 4000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, f, "cook", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	type result struct {
		meal Meal
		err  error
	}
	results := make(chan result, 2)
	record := func(key string) {
		meal, err := f.store.CreatePreparedPortion(t.Context(), inventoryOwner, key, batch.ID, testPortion("whole", 2, 3))
		results <- result{meal, err}
	}
	go record("a")
	go record("b")
	one, two := <-results, <-results
	if one.err != nil {
		one, two = two, one
	}
	if one.err != nil || one.meal.ID == "" || !errors.Is(two.err, ErrInsufficientPreparedBatch) || two.meal.ID != "" {
		t.Fatalf("concurrent prepared portions: %+v and %+v", one, two)
	}
	expectPreparedRemainder(t, f, batch, 1, 3)
	batch = preparedTestBatch(t, f, "cook2", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	go record("same")
	go record("same")
	one, two = <-results, <-results
	if one.err != nil || two.err != nil || one.meal.ID == "" || !reflect.DeepEqual(one.meal, two.meal) {
		t.Fatalf("concurrent prepared portion replay: %+v and %+v", one, two)
	}
	expectPreparedRemainder(t, f, batch, 1, 3)
}
