package nutrition

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func linkedWeightTestLot(t *testing.T, f *inventoryFixture, productID, key string, purchasedAt time.Time) StockLot {
	t.Helper()
	lot, created, err := f.store.ReceiveManualStockLot(t.Context(), inventoryOwner, key, CreateManualStockLot{
		ProductID: productID, PurchasedAt: purchasedAt, QuantityMilli: 300_000, QuantityUnit: "g",
	})
	if err != nil || !created {
		t.Fatalf("seed weight lot: %+v created=%t: %v", lot, created, err)
	}
	return lot
}

func TestRefineLinkedStockPortion(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовая крупа")
	if err != nil {
		t.Fatal(err)
	}
	lot := linkedWeightTestLot(t, f, product.ID, "purchase", time.Now().Add(-time.Hour))
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 180_000, QuantityUnit: "g"}
	meal, err := f.store.CreateStockMeal(ctx, inventoryOwner, "meal", CreateMeal{
		Name: product.Name, Date: "2026-01-05", Grams: 180, ProductID: &product.ID, StockDebit: &debit,
	})
	if err != nil {
		t.Fatal(err)
	}
	refine := RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, Grams: new(150)}
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine-weight", meal.ID, refine)
	if err != nil || result.Meal.Grams != 150 || result.StockDebit.Debit == nil || result.StockDebit.Debit.QuantityMilli != 150_000 {
		t.Fatalf("refine linked weight: %+v, %v", result, err)
	}
	expectPreparedLotBalance(t, f.store, lot, 150_000)
	if replay, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine-weight", meal.ID, refine); err != nil || !reflect.DeepEqual(replay, result) {
		t.Fatalf("replay refinement: %+v, %v", replay, err)
	}
	// The user specifies a distinct stock expense, explicitly retaining 150 g.
	explicit := RefineStockMeal{Revision: result.Meal.Revision, ProductID: product.ID, Grams: new(100), StockDebit: result.StockDebit.Debit}
	result, err = f.store.RefineStockMeal(ctx, inventoryOwner, "retain-expense", meal.ID, explicit)
	if err != nil || result.Meal.Grams != 100 || result.StockDebit.Debit == nil || result.StockDebit.Debit.QuantityMilli != 150_000 {
		t.Fatalf("refine independent expense: %+v, %v", result, err)
	}
	corrected, err := f.store.CorrectWithoutInventory(ctx, inventoryOwner, "independent-correction", meal.ID, CorrectPortion{Revision: result.Meal.Revision, Grams: 120})
	if err != nil || corrected.Grams != 120 {
		t.Fatalf("independent portion correction: %+v, %v", corrected, err)
	}
	expectPreparedLotBalance(t, f.store, lot, 150_000)
	state, err := f.store.MealStockDebit(ctx, inventoryOwner, meal.ID)
	if err != nil || state.Debit == nil || state.Debit.QuantityMilli != 150_000 {
		t.Fatalf("explicit stock expense changed: %+v, %v", state, err)
	}
}

func TestLinkedStockPortionAfterMealTimeReassignment(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый йогурт")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	late := linkedWeightTestLot(t, f, product.ID, "late", at.Add(-2*time.Hour))
	early := linkedWeightTestLot(t, f, product.ID, "early", at.Add(-9*time.Hour))
	meal, err := f.store.CreateStockMeal(ctx, inventoryOwner, "meal", CreateMeal{
		Name: product.Name, Date: at.Format(time.DateOnly), ConsumedAt: &at, Grams: 180, ProductID: &product.ID,
		StockDebit: &StockDebit{LotID: late.ID, QuantityMilli: 180_000, QuantityUnit: "g"},
	})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := f.store.CorrectMealTime(ctx, inventoryOwner, "move", meal.ID,
		CorrectMealTime{Revision: meal.Revision, ConsumedAt: at.Add(-5 * time.Hour)})
	if err != nil || len(moved.Components) != 1 || moved.Components[0].Debit == nil || moved.Components[0].Debit.LotID != early.ID {
		t.Fatalf("reassignment: %+v, %v", moved, err)
	}
	expectPreparedLotBalance(t, f.store, late, 300_000)
	expectPreparedLotBalance(t, f.store, early, 120_000)
	correction := CorrectPortion{Revision: moved.Meal.Revision, Grams: 100}
	if _, err := f.store.CorrectWithoutInventory(ctx, inventoryOwner, "correct", meal.ID, correction); !errors.Is(err, ErrInventoryWriteRequired) {
		t.Fatalf("write without inventory scope: %v", err)
	}
	unchanged, err := f.store.Meal(ctx, inventoryOwner, meal.ID)
	if err != nil || unchanged.Grams != 180 || unchanged.Revision != moved.Meal.Revision {
		t.Fatalf("permission rollback: %+v, %v", unchanged, err)
	}
	expectPreparedLotBalance(t, f.store, early, 120_000)
	corrected, err := f.store.Correct(ctx, inventoryOwner, "correct", meal.ID, correction)
	if err != nil || corrected.Grams != 100 {
		t.Fatalf("correct after reassignment: %+v, %v", corrected, err)
	}
	expectPreparedLotBalance(t, f.store, early, 200_000)
	expectPreparedLotBalance(t, f.store, late, 300_000)
	state, err := f.store.MealStockDebit(ctx, inventoryOwner, meal.ID)
	if err != nil || state.Debit == nil || state.Debit.LotID != early.ID || state.Debit.QuantityMilli != 100_000 {
		t.Fatalf("reassigned linked debit: %+v, %v", state, err)
	}
}

func TestRefineWeightWithoutStockDebit(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый продукт")
	if err != nil {
		t.Fatal(err)
	}
	meal, err := f.store.Create(ctx, inventoryOwner, "meal", CreateMeal{
		Name: product.Name, Date: "2026-01-05", Grams: 180, ProductID: &product.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine", meal.ID,
		RefineStockMeal{Revision: meal.Revision, ProductID: product.ID, Grams: new(100)})
	if err != nil || result.Meal.Grams != 100 || result.StockDebit.Status != "not_requested" || result.StockDebit.Debit != nil {
		t.Fatalf("refine without debit: %+v, %v", result, err)
	}
}
