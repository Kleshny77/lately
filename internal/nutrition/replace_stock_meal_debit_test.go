package nutrition

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func replacementTestLot(t *testing.T, f *inventoryFixture, account, productID, key string, purchasedAt time.Time) StockLot {
	t.Helper()
	lot, created, err := f.store.ReceiveManualStockLot(t.Context(), account, key, CreateManualStockLot{
		ProductID: productID, PurchasedAt: purchasedAt, QuantityMilli: 3000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("seed lot: %+v created=%t: %v", lot, created, err)
	}
	return lot
}

func TestReplaceStockMealPreservesCount(t *testing.T) {
	for _, spec := range []struct {
		name      string
		offset    time.Duration
		newStatus string
		newAmount int64
	}{
		{name: "before", offset: -time.Minute, newStatus: "confirmed", newAmount: 3000},
		{name: "at", newStatus: "confirmed", newAmount: 3000},
		{name: "after", offset: time.Minute, newStatus: "calculated", newAmount: 2000},
	} {
		t.Run(spec.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			oldProduct, oldLot, meal := seedStockMealRefinement(t, f, "Йогурт ванильный")
			newProduct, err := f.store.CreateProduct(ctx, inventoryOwner, "Йогурт клубничный")
			if err != nil {
				t.Fatal(err)
			}
			newLot := replacementTestLot(t, f, inventoryOwner, newProduct.ID, "true-lot", oldLot.ManualPurchase.PurchasedAt)
			countedAt := oldLot.ReceivedAt.Add(-time.Hour)
			consumedAt := countedAt.Add(spec.offset)
			newCount := f.count(newProduct.Name, 3000, countedAt)
			var oldCount StockCount
			if spec.offset > 0 {
				oldCount = f.count(oldProduct.Name, 3000, countedAt)
			}
			first, err := f.store.RefineStockMeal(ctx, inventoryOwner, "wrong-debit", meal.ID, RefineStockMeal{
				Revision: meal.Revision, ProductID: oldProduct.ID, ConsumedAt: &consumedAt,
				StockDebit: &StockDebit{LotID: oldLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if spec.offset <= 0 {
				// This count is saved later. The original debit has no count ID,
				// but already proves the old lot was covered.
				oldCount = f.count(oldProduct.Name, 3000, countedAt)
			}

			input := RefineStockMeal{Revision: first.Meal.Revision, ProductID: newProduct.ID, ReplaceExisting: true,
				StockDebit: &StockDebit{LotID: newLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
			result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-debit", meal.ID, input)
			if err != nil || result.Meal.ID != meal.ID || result.Meal.Revision != first.Meal.Revision+1 ||
				result.Meal.Name != newProduct.Name || result.Meal.Date != meal.Date || !result.Meal.RecordedAt.Equal(meal.RecordedAt) ||
				!reflect.DeepEqual(result.StockDebit, StockDebitState{Status: "completed", Debit: input.StockDebit}) {
				t.Fatalf("replacement result: %+v: %v", result, err)
			}
			replay, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-debit", meal.ID, input)
			if err != nil || !reflect.DeepEqual(replay, result) {
				t.Fatalf("idempotent replacement: %+v: %v", replay, err)
			}

			f.expectInventory(oldProduct.Name, "piece", "confirmed", 3000, 3000, &oldCount)
			f.expectInventory(newProduct.Name, "piece", spec.newStatus, spec.newAmount, spec.newAmount, &newCount)
			if err := f.store.Delete(ctx, inventoryOwner, "delete-replaced", meal.ID, result.Meal.Revision); err != nil {
				t.Fatal(err)
			}
			f.expectInventory(oldProduct.Name, "piece", "confirmed", 3000, 3000, &oldCount)
			f.expectInventory(newProduct.Name, "piece", "confirmed", 3000, 3000, &newCount)
			for _, lot := range []StockLot{oldLot, newLot} {
				stored, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
				if err != nil || stored.RemainingQuantityMilli != 3000 {
					t.Fatalf("expected one restoration per lot: %+v: %v", stored, err)
				}
			}
		})
	}
}

func TestReplaceStockMealRequiresTimingAndRollsBack(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Булочка")
	if err != nil {
		t.Fatal(err)
	}
	purchasedAt := time.Now().Add(-48 * time.Hour)
	oldLot := replacementTestLot(t, f, inventoryOwner, product.ID, "old-lot", purchasedAt)
	newLot := replacementTestLot(t, f, inventoryOwner, product.ID, "new-lot", purchasedAt)
	foreignProduct, err := f.store.CreateProduct(ctx, "other-owner", "Булочка")
	if err != nil {
		t.Fatal(err)
	}
	foreignLot := replacementTestLot(t, f, "other-owner", foreignProduct.ID, "foreign-lot", purchasedAt)
	count := f.count(product.Name, 6000, oldLot.ReceivedAt.Add(-time.Hour))
	originalDebit := StockDebit{LotID: oldLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	meal, err := f.store.Create(ctx, inventoryOwner, "meal-with-legacy-debit", CreateMeal{
		Name: "Моя булочка", Date: "2026-11-24", Grams: 135, ProductID: &product.ID, StockDebit: &originalDebit,
	})
	if err != nil {
		t.Fatal(err)
	}
	expectedBefore, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil {
		t.Fatal(err)
	}
	input := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, ReplaceExisting: true,
		StockDebit: &StockDebit{LotID: newLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	var timing StockDebitReplacementNeedsTiming
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, input); !errors.As(err, &timing) || !reflect.DeepEqual(timing.Count, count) || timing.RequiresExactTime {
		t.Fatalf("expected the matching manual count and no write: %+v: %v", timing, err)
	}
	confirmed := input
	confirmed.CountID, confirmed.CountPosition = &count.ID, "after"
	invalid := confirmed
	invalid.StockDebit = &StockDebit{LotID: foreignLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, invalid); !errors.Is(err, ErrStockLotNotFound) {
		t.Fatalf("foreign lot accepted: %v", err)
	}
	invalid.StockDebit = &StockDebit{LotID: newLot.ID, QuantityMilli: 4000, QuantityUnit: "piece"}
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, invalid); !errors.Is(err, ErrInsufficientStock) {
		t.Fatalf("insufficient stock accepted: %v", err)
	}
	invalid = input
	invalid.ConsumedAt = new(oldLot.ManualPurchase.PurchasedAt.Add(-time.Minute))
	var badInput InvalidStockInput
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, invalid); !errors.As(err, &badInput) || badInput.Field != "stock_debit.consumed_at" {
		t.Fatalf("impossible stock consumption time accepted: %v", err)
	}
	// Reject the replacement row after both quantity updates to exercise rollback
	// at the write boundary, not just validation before any changes.
	const constraintName = "reject_test_replacement_lot"
	alterDebits := "ALTER TABLE meal_stock_debits "
	if _, err := f.pool.Exec(ctx, alterDebits+fmt.Sprintf("ADD CONSTRAINT %s CHECK (lot_id <> '%s'::uuid)", constraintName, newLot.ID)); err != nil {
		t.Fatal(err)
	}
	var dbError *pgconn.PgError
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, confirmed); !errors.As(err, &dbError) || dbError.ConstraintName != constraintName {
		t.Fatalf("expected the replacement insert to fail: %v", err)
	}
	if _, err := f.pool.Exec(ctx, alterDebits+"DROP CONSTRAINT "+constraintName); err != nil {
		t.Fatal(err)
	}
	for lotID, want := range map[string]int64{oldLot.ID: 2000, newLot.ID: 3000} {
		stored, err := f.store.StockLot(ctx, inventoryOwner, lotID)
		if err != nil || stored.RemainingQuantityMilli != want {
			t.Fatalf("rollback changed lot %s: %+v: %v", lotID, stored, err)
		}
	}
	var receiptExists bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM meal_operations
		WHERE account_id = $1 AND operation_id = 'replacement')`, inventoryOwner).Scan(&receiptExists); err != nil || receiptExists {
		t.Fatalf("rollback stored a receipt: %t: %v", receiptExists, err)
	}
	afterFailures, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(afterFailures, expectedBefore) {
		t.Fatalf("rejected replacements changed the meal: %+v: %v", afterFailures, err)
	}
	debit, err := f.store.MealStockDebit(ctx, inventoryOwner, meal.ID)
	if err != nil || !reflect.DeepEqual(debit.Debit, &originalDebit) {
		t.Fatalf("rejected replacements changed active debit: %+v: %v", debit, err)
	}

	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, confirmed)
	if err != nil || result.Meal.Name != meal.Name || result.Meal.Grams != meal.Grams || !reflect.DeepEqual(result.StockDebit.Debit, input.StockDebit) {
		t.Fatalf("same-product replacement after owner confirmation: %+v: %v", result, err)
	}
	var conflict VersionConflict
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "stale", meal.ID, confirmed); !errors.As(err, &conflict) || conflict.Current.Revision != result.Meal.Revision {
		t.Fatalf("stale revision accepted: %v", err)
	}
	confirmed.Revision, confirmed.StockDebit = result.Meal.Revision, &originalDebit
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replacement", meal.ID, confirmed); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed operation was treated as retry: %v", err)
	}
	replacedAgain, err := f.store.RefineStockMeal(ctx, inventoryOwner, "return-to-original-lot", meal.ID, confirmed)
	if err != nil || !reflect.DeepEqual(replacedAgain.StockDebit.Debit, &originalDebit) {
		t.Fatalf("reusing a previously restored lot failed: %+v: %v", replacedAgain, err)
	}
	var all, active int
	if err := f.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE restored_at IS NULL)
		FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2`, inventoryOwner, meal.ID).Scan(&all, &active); err != nil || all != 3 || active != 1 {
		t.Fatalf("expected two restored rows and one active debit, got %d and %d: %v", all, active, err)
	}
}

func TestReplaceStockMealKeepsBeforeCountStrict(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, oldLot, meal := seedStockMealRefinement(t, f, "Йогурт Лес")
	count := f.count(product.Name, 3000, oldLot.ReceivedAt.Add(-time.Hour))
	justBefore := count.CountedAt.Add(-time.Microsecond)
	newLot := replacementTestLot(t, f, inventoryOwner, product.ID, "just-before-count", justBefore)
	atCountLot := replacementTestLot(t, f, inventoryOwner, product.ID, "at-count", count.CountedAt)
	initial, err := f.store.RefineStockMeal(ctx, inventoryOwner, "relative-old-debit", meal.ID, RefineStockMeal{
		Revision: meal.Revision, ProductID: product.ID, CountID: &count.ID, CountPosition: "before",
		StockDebit: &StockDebit{LotID: oldLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := RefineStockMeal{Revision: initial.Meal.Revision, ProductID: product.ID, ReplaceExisting: true,
		StockDebit: &StockDebit{LotID: atCountLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	var invalid InvalidStockInput
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-before", meal.ID, input); !errors.As(err, &invalid) || invalid.Field != "stock_debit.consumed_at" {
		t.Fatalf("lot bought at the count contradicts the confirmed before: %v", err)
	}
	input.StockDebit.LotID = newLot.ID
	input.ConsumedAt = &count.CountedAt
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-before", meal.ID, input); !errors.As(err, &invalid) || invalid.Field != "stock_debit.consumed_at" {
		t.Fatalf("exact time at the count contradicts the confirmed before: %v", err)
	}
	input.ConsumedAt = nil
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-before", meal.ID, input)
	if err != nil || !reflect.DeepEqual(result.StockDebit.Debit, input.StockDebit) {
		t.Fatalf("lot purchased one microsecond before the count was rejected: %+v: %v", result, err)
	}
	input.Revision = result.Meal.Revision
	input.StockDebit.LotID = oldLot.ID
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "return-before", meal.ID, input); err != nil {
		t.Fatalf("moving again changed the already confirmed endpoint: %v", err)
	}
}

func TestReplaceStockMealUsesStoredActualTime(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Йогурт")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldLot := replacementTestLot(t, f, inventoryOwner, product.ID, "wrong-lot", now.Add(-48*time.Hour))
	newLot := replacementTestLot(t, f, inventoryOwner, product.ID, "right-lot", now.Add(-36*time.Hour))
	count := f.count(product.Name, 3000, now.Add(-2*time.Hour))
	bookingTime, laterStockTime := count.CountedAt.Add(-time.Minute), count.CountedAt.Add(time.Minute)
	meal, err := f.store.Create(ctx, inventoryOwner, "with-meal-time", CreateMeal{
		Name: "Йогурт с черникой", Date: bookingTime.Format(time.DateOnly), Grams: 135, ProductID: &product.ID, ConsumedAt: &bookingTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	previous, err := f.store.RefineStockMeal(ctx, inventoryOwner, "different-old-stock-time", meal.ID, RefineStockMeal{
		Revision: meal.Revision, ProductID: product.ID, ConsumedAt: &laterStockTime,
		StockDebit: &StockDebit{LotID: oldLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := RefineStockMeal{Revision: previous.Meal.Revision, ProductID: product.ID, ReplaceExisting: true,
		StockDebit: &StockDebit{LotID: newLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	contradictory := input
	contradictory.ConsumedAt = &laterStockTime
	var invalid InvalidStockInput
	if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-by-meal-time", meal.ID, contradictory); !errors.As(err, &invalid) || invalid.Field != "stock_debit.consumed_at" {
		t.Fatalf("replacement accepted a different effective meal time: %v", err)
	}
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "replace-by-meal-time", meal.ID, input)
	if err != nil || result.Meal.ConsumedAt == nil || !result.Meal.ConsumedAt.Equal(bookingTime) ||
		!result.Meal.RecordedAt.Equal(meal.RecordedAt) || result.Meal.Date != meal.Date {
		t.Fatalf("old ledger time replaced the meal time: %+v: %v", result, err)
	}
	f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &count)
}

func TestReplaceStockMealKeepsLegacyCompositionForSameProduct(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Хлеб")
	if err != nil {
		t.Fatal(err)
	}
	confirmComposition := func(key string, protein int64) ProductComposition {
		t.Helper()
		version, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, key, ProductCompositionInput{
			SourceURL: "https://example.test/" + key,
			Nutrients: []ProductNutrientInput{{
				NutrientCode: "protein", Unit: "g", AmountMilli: &protein, BasisMilli: 100_000, BasisUnit: "g",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	originalComposition := confirmComposition("old-label", 8000)
	purchasedAt := time.Now().Add(-48 * time.Hour)
	oldLot := replacementTestLot(t, f, inventoryOwner, product.ID, "first-lot", purchasedAt)
	newLot := replacementTestLot(t, f, inventoryOwner, product.ID, "second-lot", purchasedAt)
	meal, err := f.store.Create(ctx, inventoryOwner, "legacy-composition-only", CreateMeal{
		Name: "Хлеб к завтраку", Date: "2026-11-24", Grams: 100, CompositionVersionID: &originalComposition.ID,
		StockDebit: &StockDebit{LotID: oldLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	})
	if err != nil || meal.ProductID != nil || meal.ProteinMg == nil || *meal.ProteinMg != 8000 {
		t.Fatalf("seed composition-only meal: %+v: %v", meal, err)
	}
	confirmComposition("new-label", 12000)
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "same-product-stock-only", meal.ID, RefineStockMeal{
		Revision: meal.Revision, ProductID: product.ID, ReplaceExisting: true,
		StockDebit: &StockDebit{LotID: newLot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	})
	if err != nil || result.Meal.Name != meal.Name || result.Meal.CompositionVersionID == nil ||
		*result.Meal.CompositionVersionID != originalComposition.ID || result.Meal.ProteinMg == nil || *result.Meal.ProteinMg != 8000 {
		t.Fatalf("moving lots changed the original name or composition: %+v: %v", result, err)
	}
}
