package nutrition

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testPreparedCorrection(revision int64, basis string, numerator, denominator int64) CorrectPreparedPortion {
	return CorrectPreparedPortion{
		Revision: revision, Basis: basis, Fraction: PreparedBatchFraction{Numerator: numerator, Denominator: denominator},
	}
}

func correctTestPreparedPortion(t *testing.T, f *inventoryFixture, previous Meal, operation, basis string, numerator, denominator int64) Meal {
	t.Helper()
	meal, err := f.store.CorrectPreparedPortion(t.Context(), inventoryOwner, operation, previous.ID,
		testPreparedCorrection(previous.Revision, basis, numerator, denominator))
	if err != nil || meal.PreparedPortion == nil || meal.ID != previous.ID || meal.Revision != previous.Revision+1 ||
		meal.Name != previous.Name || meal.Date != previous.Date || !meal.RecordedAt.Equal(previous.RecordedAt) ||
		meal.PreparedPortion.BatchID != previous.PreparedPortion.BatchID {
		t.Fatalf("corrected portion = %+v, previous = %+v: %v", meal, previous, err)
	}
	return meal
}

func TestCorrectPreparedPortionKeepsMealAndRecalculates(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, debit := preparedProteinIngredient(t, f, "Тестовый ингредиент", "g")
	compositionDate := time.Now().Add(-time.Hour).Truncate(time.Minute)
	setProtein := func(amount int64, basisUnit string) {
		t.Helper()
		version := prepareProteinComposition(t, f, product, ProductNutrientInput{
			NutrientCode: "protein", AmountMilli: &amount, Unit: "g", BasisMilli: 1000, BasisUnit: basisUnit,
		})
		compositionDate = compositionDate.Add(time.Minute)
		if _, err := f.pool.Exec(ctx, `UPDATE food_product_composition_versions SET recorded_at=$3
			WHERE account_id=$1 AND id=$2`, inventoryOwner, version.ID, compositionDate); err != nil {
			t.Fatal(err)
		}
	}
	setProtein(1000, "g")
	batch := preparedTestBatch(t, f, "cook", new(800), debit)
	original := recordTestPortion(t, f, batch, "eat-half", testPortion("whole", 1, 2))
	if original.Grams != 400 || original.ProteinMg == nil || *original.ProteinMg != 500 {
		t.Fatalf("original portion = %+v", original)
	}
	if _, err := f.store.Create(ctx, inventoryOwner, "weighed-meal", CreateMeal{
		Name: "Обычная еда", Date: testPreparedDate, Grams: 100, ProteinMgPer100g: new(7500),
	}); err != nil {
		t.Fatal(err)
	}
	expectSummary := func(want, known int64) {
		t.Helper()
		summary, err := f.store.Summary(ctx, inventoryOwner, testPreparedDate)
		if err != nil || summary.KnownProtein == nil || *summary.KnownProtein != want || summary.ProteinCount != known || summary.MealCount != 2 {
			t.Fatalf("summary = %+v, want two meals, %d known and %d mg: %v", summary, known, want, err)
		}
	}
	expectSummary(8000, 2)

	setProtein(3000, "g")
	quarter := correctTestPreparedPortion(t, f, original, "correct-quarter", "whole", 1, 4)
	if quarter.Grams != 200 || quarter.ProteinMg == nil || *quarter.ProteinMg != 750 ||
		quarter.PreparedPortion.Fraction != (PreparedBatchFraction{Numerator: 1, Denominator: 4}) {
		t.Fatalf("quarter after new composition = %+v", quarter)
	}
	expectPreparedRemainder(t, f, batch, 3, 4)
	expectSummary(8250, 2)
	half := correctTestPreparedPortion(t, f, quarter, "correct-half", "whole", 1, 2)
	if half.Grams != 400 || half.ProteinMg == nil || *half.ProteinMg != 1500 {
		t.Fatalf("half after correction = %+v", half)
	}
	expectPreparedRemainder(t, f, batch, 1, 2)
	expectSummary(9000, 2)

	replay, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "correct-quarter", strings.ToUpper(original.ID),
		testPreparedCorrection(original.Revision, "whole", 2, 8))
	if err != nil || !reflect.DeepEqual(replay, quarter) {
		t.Fatalf("old correction replay = %+v, want %+v: %v", replay, quarter, err)
	}
	expectPreparedRemainder(t, f, batch, 1, 2)
	setProtein(3000, "ml")
	third := correctTestPreparedPortion(t, f, half, "correct-third", "whole", 1, 3)
	if third.Grams != 267 || third.ProteinMg != nil {
		t.Fatalf("incompatible latest composition should leave protein unknown: %+v", third)
	}
	expectPreparedRemainder(t, f, batch, 2, 3)
	expectSummary(7500, 1)
	history, err := f.store.History(ctx, inventoryOwner, original.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{original, quarter, half, third}) {
		t.Fatalf("correction revisions = %+v: %v", history, err)
	}
	changes, err := f.store.Changes(ctx, inventoryOwner, 2, 10)
	if err != nil || changes.Cursor != 5 || len(changes.Changes) != 3 ||
		!reflect.DeepEqual(changes.Changes[0].Meal, &quarter) || !reflect.DeepEqual(changes.Changes[1].Meal, &half) ||
		!reflect.DeepEqual(changes.Changes[2].Meal, &third) {
		t.Fatalf("correction events = %+v: %v", changes, err)
	}
	for range 2 {
		if err := f.store.Delete(ctx, inventoryOwner, "delete-corrected", original.ID, third.Revision); err != nil {
			t.Fatal(err)
		}
		expectPreparedRemainder(t, f, batch, 1, 1)
	}
	lot, err := f.store.StockLot(ctx, inventoryOwner, debit.LotID)
	if err != nil || lot.RemainingQuantityMilli != 2000 {
		t.Fatalf("meal correction changed a consumed raw ingredient lot: %+v: %v", lot, err)
	}
}

func TestCorrectPreparedPortionUsesAvailableRemainderAndKeepsOtherPortions(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, f, "cook", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	first := recordTestPortion(t, f, batch, "one-fifth", testPortion("whole", 1, 5))
	other := recordTestPortion(t, f, batch, "half-left", testPortion("remaining", 1, 2))
	expectPreparedRemainder(t, f, batch, 2, 5)
	corrected := correctTestPreparedPortion(t, f, first, "replace-relative", "remaining", 1, 2)
	if corrected.PreparedPortion.Fraction != (PreparedBatchFraction{Numerator: 3, Denominator: 10}) || corrected.Grams != 0 {
		t.Fatalf("replacement is not half the available remainder: %+v", corrected)
	}
	expectPreparedRemainder(t, f, batch, 3, 10)
	otherRead, err := f.store.Meal(ctx, inventoryOwner, other.ID)
	if err != nil || !reflect.DeepEqual(otherRead, other) {
		t.Fatalf("separate portion changed after replacement: %+v: %v", otherRead, err)
	}
	if meal, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "oversized", first.ID,
		testPreparedCorrection(corrected.Revision, "whole", 3, 4)); meal.ID != "" || !errors.Is(err, ErrInsufficientPreparedBatch) {
		t.Fatalf("oversized replacement = %+v: %v", meal, err)
	}
	expectPreparedRemainder(t, f, batch, 3, 10)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-replacement", corrected.ID, corrected.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 3, 5)
}

func TestCorrectPreparedPortionUsesDenominatorsOfSurvivingMeals(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 4000, time.Now().Add(-time.Hour)), time.Time{})
	ingredient := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"}
	batch := preparedTestBatch(t, f, "cook", nil, ingredient)
	small := recordTestPortion(t, f, batch, "small", testPortion("whole", 1, 100_000_001))
	replaced := correctTestPreparedPortion(t, f, small, "replace-small", "whole", 1, 100_000_003)
	if replaced.PreparedPortion.Fraction != (PreparedBatchFraction{Numerator: 1, Denominator: 100_000_003}) {
		t.Fatalf("excluded fraction was not replaced: %+v", replaced)
	}
	expectPreparedRemainder(t, f, batch, 100_000_002, 100_000_003)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-replaced", replaced.ID, replaced.Revision); err != nil {
		t.Fatal(err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)

	batch = preparedTestBatch(t, f, "cook-for-limit", nil, ingredient)
	first := recordTestPortion(t, f, batch, "keep-first", testPortion("whole", 1, 100_000_001))
	second := recordTestPortion(t, f, batch, "keep-second", testPortion("whole", 99_999_999, 200_000_002))
	old := recordTestPortion(t, f, batch, "before-unsafe", testPortion("whole", 1, 4))
	expectPreparedRemainder(t, f, batch, 1, 4)
	// The new remainder alone fits, but deleting a surviving meal would
	// require combining denominators beyond the exact JSON bound.
	if meal, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "unsafe", old.ID,
		testPreparedCorrection(old.Revision, "whole", 1, 100_000_003)); meal.ID != "" || !errors.Is(err, ErrPreparedFractionLimit) {
		t.Fatalf("unsafe denominator combination = %+v: %v", meal, err)
	}
	stillOld, err := f.store.Meal(ctx, inventoryOwner, old.ID)
	if err != nil || !reflect.DeepEqual(stillOld, old) {
		t.Fatalf("failed correction changed old portion: %+v: %v", stillOld, err)
	}
	expectPreparedRemainder(t, f, batch, 1, 4)
	for _, deletion := range []struct {
		key  string
		meal Meal
	}{{"delete-old", old}, {"delete-first", first}, {"delete-second", second}} {
		if err := f.store.Delete(ctx, inventoryOwner, deletion.key, deletion.meal.ID, deletion.meal.Revision); err != nil {
			t.Fatal(err)
		}
	}
	expectPreparedRemainder(t, f, batch, 1, 1)
}

func TestCorrectPreparedPortionRejectsConflictsAndRollsBack(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	batch := preparedTestBatch(t, f, "cook", nil, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	original := recordTestPortion(t, f, batch, "eat-half", testPortion("whole", 1, 2))
	weight, err := f.store.Create(ctx, inventoryOwner, "ordinary", CreateMeal{Name: "Обычная еда", Date: testPreparedDate, Grams: 100})
	if err != nil {
		t.Fatal(err)
	}
	valid := testPreparedCorrection(original.Revision, "whole", 1, 4)
	for _, test := range []struct {
		input CorrectPreparedPortion
		field string
	}{
		{testPreparedCorrection(0, "whole", 1, 4), "revision"},
		{testPreparedCorrection(maxPreparedPortionRevision+1, "whole", 1, 4), "revision"},
		{testPreparedCorrection(1, "unknown", 1, 4), "basis"},
		{testPreparedCorrection(1, "whole", 5, 4), "fraction"},
		{testPreparedCorrection(1, "whole", 1, maxPreparedFractionPart+1), "fraction"},
	} {
		if meal, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "bad", original.ID, test.input); meal.ID != "" || !errors.Is(err, InvalidStockInput{Field: test.field}) {
			t.Fatalf("invalid correction field %s: %+v: %v", test.field, meal, err)
		}
	}
	for _, test := range []struct {
		name, account, operation, id string
		want                         error
	}{
		{"foreign", "other-owner", "correct", original.ID, ErrNotFound},
		{"missing", inventoryOwner, "correct", "ac287016-4f2b-4b15-8b44-80394af36c33", ErrNotFound},
		{"weight", inventoryOwner, "correct", weight.ID, ErrMealHasNoPreparedPortion},
		{"create key", inventoryOwner, "eat-half", original.ID, ErrOperationReuse},
	} {
		if meal, err := f.store.CorrectPreparedPortion(ctx, test.account, test.operation, test.id, valid); meal.ID != "" || !errors.Is(err, test.want) {
			t.Fatalf("correction of %s = %+v: got %v, want %v", test.name, meal, err, test.want)
		}
	}

	before := snapshotRecoveryRehearsal(t, f.pool)
	if _, err := f.pool.Exec(ctx, `ALTER TABLE meal_changes ADD CONSTRAINT reject_test_revision
		CHECK ((meal->>'revision') IS DISTINCT FROM '2')`); err != nil {
		t.Fatal(err)
	}
	if meal, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "retry", original.ID, valid); meal.ID != "" || err == nil {
		t.Fatalf("failed sync returned a corrected meal: %+v: %v", meal, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	expectPreparedRemainder(t, f, batch, 1, 2)
	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes DROP CONSTRAINT reject_test_revision"); err != nil {
		t.Fatal(err)
	}
	quarter := correctTestPreparedPortion(t, f, original, "retry", "whole", 1, 4)
	expectPreparedRemainder(t, f, batch, 3, 4)
	if _, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "retry", original.ID, testPreparedCorrection(1, "whole", 1, 3)); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed payload for accepted key: %v", err)
	}
	if _, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "stale", original.ID, valid); err != nil {
		var conflict VersionConflict
		if !errors.As(err, &conflict) || !reflect.DeepEqual(conflict.Current, quarter) {
			t.Fatalf("stale revision did not return the current meal: %v", err)
		}
	} else {
		t.Fatal("stale revision changed the meal")
	}

	type result struct {
		meal Meal
		err  error
	}
	results := make(chan result, 2)
	run := func(key string) {
		meal, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, key, original.ID, testPreparedCorrection(quarter.Revision, "whole", 1, 3))
		results <- result{meal, err}
	}
	go run("race-a")
	go run("race-b")
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	var conflict VersionConflict
	if winner.err != nil || winner.meal.Revision != 3 || loser.meal.ID != "" ||
		!errors.As(loser.err, &conflict) || !reflect.DeepEqual(conflict.Current, winner.meal) {
		t.Fatalf("parallel corrections = %+v and %+v", winner, loser)
	}
	expectPreparedRemainder(t, f, batch, 2, 3)
	if err := f.store.Delete(ctx, inventoryOwner, "delete", winner.meal.ID, winner.meal.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CorrectPreparedPortion(ctx, inventoryOwner, "after-deletion", original.ID,
		testPreparedCorrection(winner.meal.Revision, "whole", 1, 2)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted meal correction: %v", err)
	}
	expectPreparedRemainder(t, f, batch, 1, 1)
}
