package nutrition

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func seedStockMealRefinement(t *testing.T, f *inventoryFixture, name string) (Product, StockLot, Meal) {
	t.Helper()
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, name)
	if err != nil {
		t.Fatal(err)
	}
	lot, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "whole-purchase", CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Now().Add(-48 * time.Hour), QuantityMilli: 3000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("seed lot: %+v created=%t: %v", lot, created, err)
	}
	meal, err := f.store.Create(ctx, inventoryOwner, "old-estimate", CreateMeal{
		Name: "Прежняя общая оценка", Date: "2025-02-02", Grams: 135, ProteinMgPer100g: new(8000),
	})
	if err != nil {
		t.Fatal(err)
	}
	return product, lot, meal
}

func TestRefineStockMealCountAndOriginalMeal(t *testing.T) {
	for _, spec := range []struct {
		name        string
		position    string
		lateReceipt bool
		status      string
		balance     int64
	}{
		{"no count", "", false, "calculated", 2000},
		{"before count", "before", false, "confirmed", 3000},
		{"after count", "after", false, "calculated", 2000},
		{"late registration and before count", "before", true, "confirmed", 3000},
		{"late registration and after count", "after", true, "calculated", 2000},
	} {
		t.Run(spec.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			product, lot, meal := seedStockMealRefinement(t, f, "Йогурт Север")
			const density = 12000
			version, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "test-label", ProductCompositionInput{
				SourceURL: "https://example.test/label",
				Nutrients: []ProductNutrientInput{{
					NutrientCode: "protein", Unit: "g", AmountMilli: new(int64(density)), BasisMilli: 100_000, BasisUnit: "g",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
			command := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, Grams: new(180), StockDebit: &debit}
			var count *StockCount
			if spec.position != "" {
				countedAt := lot.ReceivedAt
				if spec.lateReceipt {
					countedAt = countedAt.Add(-time.Hour)
				}
				count = new(f.count(product.Name, 3000, countedAt))
				command.CountID, command.CountPosition = &count.ID, spec.position
			}
			refined, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine-package", meal.ID, command)
			if err != nil {
				t.Fatal(err)
			}
			if refined.Meal.ID != meal.ID || refined.Meal.Date != meal.Date || !refined.Meal.RecordedAt.Equal(meal.RecordedAt) ||
				refined.Meal.Grams != 180 || refined.Meal.Revision != 2 || refined.Meal.ProductID == nil || *refined.Meal.ProductID != product.ID ||
				refined.Meal.ProteinMg == nil || *refined.Meal.ProteinMg != 21600 ||
				refined.Meal.CompositionVersionID == nil || *refined.Meal.CompositionVersionID != version.ID || refined.TimeCount != nil || refined.RequiresExactTime ||
				!reflect.DeepEqual(refined.StockDebit, StockDebitState{Status: "completed", Debit: &debit}) {
				t.Fatalf("refined result: %+v", refined)
			}
			f.expectInventory(product.Name, "piece", spec.status, spec.balance, spec.balance, count)
			stored, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
			if err != nil || stored.RemainingQuantityMilli != 2000 {
				t.Fatalf("lot should lose exactly one package: %+v %v", stored, err)
			}
			var first, last, recorded time.Time
			var anchor, side *string
			if err := f.pool.QueryRow(ctx, `SELECT spent_not_before, spent_not_after, debited_at, time_count_id::text, count_position
				FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2`, inventoryOwner, meal.ID).
				Scan(&first, &last, &recorded, &anchor, &side); err != nil {
				t.Fatal(err)
			}
			if first.After(last) || last.After(recorded) || !reflect.DeepEqual(anchor, command.CountID) ||
				(count == nil && (side != nil || !first.Equal(lot.ManualPurchase.PurchasedAt))) ||
				(count != nil && (side == nil || *side != spec.position)) ||
				(spec.position == "before" && !last.Equal(count.CountedAt)) ||
				(spec.position == "after" && !first.Equal(count.CountedAt)) {
				t.Fatalf("invalid persisted timing: [%v,%v] recorded %v anchor=%v side=%v", first, last, recorded, anchor, side)
			}
			replay, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine-package", meal.ID, command)
			if err != nil || !reflect.DeepEqual(refined, replay) {
				t.Fatalf("idempotent retry: %+v %v", replay, err)
			}
			history, err := f.store.History(ctx, inventoryOwner, meal.ID)
			if err != nil || !reflect.DeepEqual(history, []Meal{meal, refined.Meal}) {
				t.Fatalf("only the original and revised meal should be recorded: %+v %v", history, err)
			}
			summary, err := f.store.Summary(ctx, inventoryOwner, meal.Date)
			if err != nil || summary.MealCount != 1 || summary.ProteinCount != 1 ||
				summary.KnownProtein == nil || *summary.KnownProtein != 21600 {
				t.Fatalf("day should have one meal with revised protein: %+v %v", summary, err)
			}
			if spec.lateReceipt {
				if err := f.store.Delete(ctx, inventoryOwner, "delete-refined-meal", meal.ID, refined.Meal.Revision); err != nil {
					t.Fatal(err)
				}
				f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, count)
			}
		})
	}
}

func TestRefineStockMealExactTimeWithLateRegistration(t *testing.T) {
	for _, spec := range []struct {
		name       string
		offset     time.Duration
		status     string
		balance    int64
		laterCount bool
	}{
		{"before count", -time.Minute, "confirmed", 3000, false},
		{"at count", 0, "confirmed", 3000, false},
		{"after count", time.Minute, "calculated", 2000, false},
		{"after count followed by newer count", time.Minute, "calculated", 2000, true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			product, lot, meal := seedStockMealRefinement(t, f, "Йогурт Север")
			count := f.count(product.Name, 3000, lot.ReceivedAt.Add(-time.Hour))
			spentAt := count.CountedAt.Add(spec.offset)
			input := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, ConsumedAt: &spentAt,
				StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
			refined, err := f.store.RefineStockMeal(ctx, inventoryOwner, "confirm-exact-time", meal.ID, input)
			if err != nil || refined.StockDebit.Status != "completed" || refined.TimeCount != nil {
				t.Fatalf("refine with exact time: %+v: %v", refined, err)
			}
			f.expectInventory(product.Name, "piece", spec.status, spec.balance, spec.balance, &count)

			var first, last time.Time
			var anchor *string
			if err := f.pool.QueryRow(ctx, `SELECT spent_not_before, spent_not_after, time_count_id::text
				FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2`, inventoryOwner, meal.ID).
				Scan(&first, &last, &anchor); err != nil {
				t.Fatal(err)
			}
			if !first.Equal(spentAt) || !last.Equal(spentAt) {
				t.Fatalf("physical time was replaced with count time: [%v, %v]", first, last)
			}
			if anchor == nil || *anchor != count.ID {
				t.Fatal("late registration should use the matching count as baseline")
			}
			if spec.laterCount {
				later := f.count(product.Name, 2000, spentAt)
				f.expectInventory(product.Name, "piece", "confirmed", 2000, 2000, &later)
				return
			}
			if err := f.store.Delete(ctx, inventoryOwner, "delete-exact-meal", meal.ID, refined.Meal.Revision); err != nil {
				t.Fatal(err)
			}
			f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &count)
			replay, err := f.store.RefineStockMeal(ctx, inventoryOwner, "confirm-exact-time", meal.ID, input)
			if err != nil || !reflect.DeepEqual(replay, refined) {
				t.Fatalf("exact refinement should replay the original receipt: %+v %v", replay, err)
			}
			snapshot, err := f.store.Snapshot(ctx, inventoryOwner)
			if err != nil || snapshot.Cursor != 3 || len(snapshot.Meals) != 0 {
				t.Fatalf("replayed refinement restored a deleted meal: %+v %v", snapshot, err)
			}
			f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &count)
		})
	}
}

func TestRefineStockMealTimingQuestionAndLaterCount(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, lot, meal := seedStockMealRefinement(t, f, "Йогурт Север")
	first := f.count(product.Name, 3000, lot.ReceivedAt)
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	proposed := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, StockDebit: &debit}
	pending, err := f.store.RefineStockMeal(ctx, inventoryOwner, "clarify-food", meal.ID, proposed)
	if err != nil || pending.Meal.Revision != 2 || pending.Meal.ProductID == nil || *pending.Meal.ProductID != product.ID ||
		pending.Meal.Grams != meal.Grams || pending.Meal.ProteinMg != nil ||
		!reflect.DeepEqual(pending.StockDebit, StockDebitState{Status: "pending", Reason: "timing_unknown"}) ||
		!reflect.DeepEqual(pending.TimeCount, &first) || pending.RequiresExactTime {
		t.Fatalf("question should save only the food: %+v %v", pending, err)
	}
	f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &first)
	remaining, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || remaining.RemainingQuantityMilli != 3000 {
		t.Fatalf("asking a timing question should leave the lot unchanged: %+v %v", remaining, err)
	}
	for _, complete := range []func() (StockDebitState, error){
		func() (StockDebitState, error) {
			return f.store.CompleteStockDebit(ctx, inventoryOwner, meal.ID, debit)
		},
		func() (StockDebitState, error) {
			return f.store.CompleteStockMealDebit(ctx, inventoryOwner, meal.ID, debit)
		},
	} {
		if _, err := complete(); !errors.Is(err, ErrStockTimingConfirmationRequired) {
			t.Fatalf("old completion bypassed the timing question: %v", err)
		}
	}

	second := f.count(product.Name, 3000, time.Now())
	resolved := proposed
	resolved.Revision = pending.Meal.Revision
	resolved.CountID, resolved.CountPosition = &first.ID, "after"
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "confirm-chronology", meal.ID, resolved)
	if err != nil || result.Meal.Revision != 3 || result.StockDebit.Status != "completed" || result.TimeCount != nil {
		t.Fatalf("chronology should complete one debit: %+v %v", result, err)
	}
	f.expectInventory(product.Name, "piece", "calculated", 2000, 3000, &second)
	later := f.count(product.Name, 2000, time.Now())
	f.expectInventory(product.Name, "piece", "confirmed", 2000, 2000, &later)
	replay, err := f.store.RefineStockMeal(ctx, inventoryOwner, "clarify-food", meal.ID, proposed)
	if err != nil || !reflect.DeepEqual(replay, pending) {
		t.Fatalf("old operation must retain its exact question receipt: %+v %v", replay, err)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete-after-clarification", meal.ID, result.Meal.Revision); err != nil {
		t.Fatal(err)
	}
	replay, err = f.store.RefineStockMeal(ctx, inventoryOwner, "confirm-chronology", meal.ID, resolved)
	if err != nil || !reflect.DeepEqual(replay, result) {
		t.Fatalf("old completion receipt should replay without restoring the meal: %+v %v", replay, err)
	}
	state, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || state.Cursor != 4 || len(state.Meals) != 0 {
		t.Fatalf("replayed operation restored removed meal: %+v %v", state, err)
	}
	lot, err = f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || lot.RemainingQuantityMilli != 3000 {
		t.Fatalf("replay after deletion debited the lot again: %+v %v", lot, err)
	}
}

func TestRefineStockMealBroadCountAndExplicitTime(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, lot, meal := seedStockMealRefinement(t, f, "Йогурт Север")
	broad := f.count("Йогурт", 3000, lot.ReceivedAt)
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	command := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, StockDebit: &debit}
	pending, err := f.store.RefineStockMeal(ctx, inventoryOwner, "broad-question", meal.ID, command)
	if err != nil || pending.StockDebit.Reason != "timing_unknown" || pending.TimeCount == nil || pending.TimeCount.ID != broad.ID || !pending.RequiresExactTime {
		t.Fatalf("broad count should require checking: %+v %v", pending, err)
	}
	command.Revision = pending.Meal.Revision
	command.CountID, command.CountPosition = &broad.ID, "before"
	_, err = f.store.RefineStockMeal(ctx, inventoryOwner, "broad-confirmation", meal.ID, command)
	if !errors.Is(err, InvalidStockInput{Field: "stock_debit.count_id"}) {
		t.Fatalf("broad count should not establish an exact lot-relative timestamp: %v", err)
	}
	command.CountID, command.CountPosition = nil, ""
	command.ConsumedAt = new(lot.ManualPurchase.PurchasedAt.Add(-time.Hour))
	_, err = f.store.RefineStockMeal(ctx, inventoryOwner, "before-purchase", meal.ID, command)
	if !errors.Is(err, InvalidStockInput{Field: "stock_debit.consumed_at"}) {
		t.Fatalf("consumption before purchase should fail: %v", err)
	}
	command.ConsumedAt = new(lot.ManualPurchase.PurchasedAt.Add(time.Hour))
	refined, err := f.store.RefineStockMeal(ctx, inventoryOwner, "confirmed-physical-time", meal.ID, command)
	if err != nil || refined.StockDebit.Status != "completed" || refined.Meal.Revision != 3 {
		t.Fatalf("confirmed time may precede the lot's registration: %+v %v", refined, err)
	}
	f.expectInventory("Йогурт", "piece", "confirmed", 3000, 3000, &broad)
	f.expectInventory(product.Name, "piece", "unknown", 0, 0, nil)
	lot, err = f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || lot.RemainingQuantityMilli != 2000 {
		t.Fatalf("the confirmed meal must still debit the identified lot: %+v, %v", lot, err)
	}
}

func TestRefineStockMealRejectedContextIsAtomic(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, lot, meal := seedStockMealRefinement(t, f, "Йогурт Север")
	otherProduct, err := f.store.CreateProduct(ctx, inventoryOwner, "Кефир Берег")
	if err != nil {
		t.Fatal(err)
	}
	foreignCount, _, err := f.store.CreateStockCount(ctx, "other-owner", CreateStockCount{
		Name: product.Name, QuantityMilli: new(int64(3000)), QuantityUnit: "piece", CountedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	input := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	const operation = "only-valid-refinement-can-claim-key"
	if _, err := f.store.RefineStockMeal(ctx, "other-owner", operation, meal.ID, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account reached the meal: %v", err)
	}
	mismatch := input
	mismatch.ProductID = otherProduct.ID
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, operation, meal.ID, mismatch); !errors.Is(err, ErrStockProductMismatch) {
		t.Fatalf("mismatched product accepted: %v", err)
	}
	mismatch = input
	mismatch.CountID, mismatch.CountPosition = &foreignCount.ID, "after"
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, operation, meal.ID, mismatch); !errors.Is(err, ErrStockCountNotFound) {
		t.Fatalf("foreign count accepted: %v", err)
	}
	refined, err := f.store.RefineStockMeal(ctx, inventoryOwner, operation, meal.ID, input)
	if err != nil || refined.Meal.Revision != 2 || refined.StockDebit.Status != "completed" {
		t.Fatalf("valid context should still succeed against the original revision: %+v %v", refined, err)
	}
	mismatch = input
	mismatch.Grams = new(111)
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, operation, meal.ID, mismatch); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed operation was treated as retry: %v", err)
	}
	var conflict VersionConflict
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "stale", meal.ID, input); !errors.As(err, &conflict) || conflict.Current.Revision != 2 {
		t.Fatalf("stale revision accepted: %v", err)
	}
	mismatch.Revision = refined.Meal.Revision
	mismatch.StockDebit = new(StockDebit{LotID: lot.ID, QuantityMilli: 2000, QuantityUnit: "piece"})
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-active-debit", meal.ID, mismatch); !errors.Is(err, ErrStockDebitAlreadyCompleted) {
		t.Fatalf("active debit overwritten: %v", err)
	}
	f.expectInventory(product.Name, "piece", "calculated", 2000, 2000, nil)
	state, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || state.Cursor != 2 || !reflect.DeepEqual(state.Meals, []Meal{refined.Meal}) {
		t.Fatalf("rejected context changed history: %+v %v", state, err)
	}
}
