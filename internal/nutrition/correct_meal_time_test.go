package nutrition

import (
	"testing"
	"time"
)

func TestMealTimeCorrectionCannotRefineToLaterPurchase(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 5, 20, 0, 0, 0, time.UTC)
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый продукт")
	if err != nil {
		t.Fatal(err)
	}
	lot := replacementTestLot(t, f, inventoryOwner, product.ID, "late", at.Add(-2*time.Hour))
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	meal, err := f.store.CreateStockMeal(ctx, inventoryOwner, "meal", CreateMeal{
		Name: product.Name, Grams: 100, Date: at.Format(time.DateOnly), ConsumedAt: &at,
		StockDebit: &debit,
	})
	if err != nil {
		t.Fatal(err)
	}
	corrected, err := f.store.CorrectMealTime(ctx, inventoryOwner, "move", meal.ID, CorrectMealTime{Revision: 1, ConsumedAt: at.Add(-5 * time.Hour)})
	if err != nil || len(corrected.Components) != 1 || corrected.Components[0].Status != ComponentStockPending {
		t.Fatalf("time correction: %+v %v", corrected, err)
	}
	for i, providedTime := range []*time.Time{nil, &at} {
		key := "refine-without-time"
		if i == 1 {
			key = "refine-with-conflicting-time"
		}
		if _, err := f.store.RefineStockMeal(ctx, inventoryOwner, key, meal.ID, RefineStockMeal{
			Revision: 2, ProductID: product.ID, StockDebit: &debit, ConsumedAt: providedTime,
		}); err == nil {
			t.Fatalf("later purchase was accepted with time %v", providedTime)
		}
	}
	stock, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || stock.RemainingQuantityMilli != 3000 {
		t.Fatalf("late lot changed: %+v %v", stock, err)
	}
	state, err := f.store.MealStockDebit(ctx, inventoryOwner, meal.ID)
	if err != nil || state.Status != "pending" {
		t.Fatalf("debit no longer pending: %+v %v", state, err)
	}
}

func TestMealTimeCorrectionArchivesClosedComponentMovement(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	purchased := at.Add(-time.Hour)
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовая закрытая упаковка")
	if err != nil {
		t.Fatal(err)
	}
	lot := replacementTestLot(t, f, inventoryOwner, product.ID, "closed", purchased)
	if _, err := f.pool.Exec(ctx, `UPDATE inventory_lots SET received_at=$3 WHERE account_id=$1 AND id=$2`,
		inventoryOwner, lot.ID, purchased); err != nil {
		t.Fatal(err)
	}
	recorded, err := f.store.CreateComponentStockMeal(ctx, inventoryOwner, "meal", CreateComponentStockMeal{
		Meal: CreateMeal{Name: product.Name, Date: at.Format(time.DateOnly), ConsumedAt: &at, Grams: 100},
		Components: []ComponentStockInput{{Name: product.Name,
			Debit:                  &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
			ExpectedRemainingMilli: new(int64(3000))}},
	})
	if err != nil || len(recorded.Components) != 1 || recorded.Components[0].Status != ComponentStockCompleted {
		t.Fatalf("component creation: %+v %v", recorded, err)
	}
	finished, _, err := f.store.FinishStockLot(ctx, inventoryOwner, "finish", lot.ID)
	if err != nil {
		t.Fatal(err)
	}
	count := f.count(product.Name, 3000, at.Add(-time.Minute))
	f.expectInventory(product.Name, "piece", "empty", 0, 0, &count)
	edit := CorrectMealTime{Revision: recorded.Meal.Revision, ConsumedAt: purchased.Add(-time.Minute)}
	for range 2 {
		corrected, err := f.store.CorrectMealTime(ctx, inventoryOwner, "move", recorded.Meal.ID, edit)
		if err != nil || len(corrected.Components) != 1 || corrected.Components[0].Status != ComponentStockPending {
			t.Fatalf("time correction: %+v %v", corrected, err)
		}
		f.expectInventory(product.Name, "piece", "empty", 0, 0, &count)
	}
	var archived, active int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE restored_at > $4 AND spent_not_before=$5 AND spent_not_after=$5 AND quantity_milli=1000),
		count(*) FILTER (WHERE restored_at IS NULL) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND lot_id=$3`,
		inventoryOwner, recorded.Meal.ID, lot.ID, finished.FinishedAt, at).Scan(&archived, &active); err != nil || archived != 1 || active != 0 {
		t.Fatalf("historical ledger: archived=%d active=%d %v", archived, active, err)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete", recorded.Meal.ID, 2); err != nil {
		t.Fatal(err)
	}
	f.expectInventory(product.Name, "piece", "empty", 0, 0, &count)
}

func TestMealTimeCorrectionArchivesLateCountComponentLink(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	purchased := at.Add(-time.Hour)
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовая поздняя упаковка")
	if err != nil {
		t.Fatal(err)
	}
	lot := replacementTestLot(t, f, inventoryOwner, product.ID, "late", purchased)
	recorded, err := f.store.CreateComponentStockMeal(ctx, inventoryOwner, "meal", CreateComponentStockMeal{
		Meal: CreateMeal{Name: product.Name, Date: at.Format(time.DateOnly), ConsumedAt: &at, Grams: 100},
		Components: []ComponentStockInput{{Name: product.Name,
			Debit:                  &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
			ExpectedRemainingMilli: new(int64(3000))}},
	})
	if err != nil || len(recorded.Components) != 1 || recorded.Components[0].Status != ComponentStockCompleted {
		t.Fatalf("component creation: %+v %v", recorded, err)
	}
	count := f.count(product.Name, 0, at.Add(time.Minute))
	f.expectInventory(product.Name, "piece", "empty", 0, 0, &count)
	edit := CorrectMealTime{Revision: recorded.Meal.Revision, ConsumedAt: purchased.Add(-time.Minute)}
	corrected, err := f.store.CorrectMealTime(ctx, inventoryOwner, "move", recorded.Meal.ID, edit)
	if err != nil || len(corrected.Components) != 1 || corrected.Components[0].Status != ComponentStockPending {
		t.Fatalf("time correction: %+v %v", corrected, err)
	}
	f.expectInventory(product.Name, "piece", "empty", 0, 0, &count)
	var archived int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2
		AND lot_id=$3 AND restored_at IS NOT NULL AND time_count_id=$4 AND count_position='before'`,
		inventoryOwner, recorded.Meal.ID, lot.ID, count.ID).Scan(&archived); err != nil || archived != 1 {
		t.Fatalf("late count history: archived=%d %v", archived, err)
	}
}
