package nutrition

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestMealTimeCorrectionReconcilesStock(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, n := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("mixed=%t/earlier=%d", mixed, n), func(t *testing.T) {
				f := openInventoryFixture(t)
				ctx := t.Context()
				const owner = inventoryOwner
				product, err := f.store.CreateProduct(ctx, owner, "Тестовый йогурт")
				if err != nil {
					t.Fatal(err)
				}
				at := time.Date(2026, 1, 5, 20, 0, 0, 0, time.FixedZone("MSK", 3*3600))
				late := replacementTestLot(t, f, owner, product.ID, "late", at.Add(-2*time.Hour))
				var earlier []StockLot
				for i := 0; i < n; i++ {
					earlier = append(earlier, replacementTestLot(t, f, owner, product.ID, fmt.Sprintf("earlier-%d", i), at.Add(-9*time.Hour)))
				}
				other, err := f.store.CreateProduct(ctx, owner, "Тестовый кефир")
				if err != nil {
					t.Fatal(err)
				}
				stable := replacementTestLot(t, f, owner, other.ID, "kefir", at.Add(-10*time.Hour))
				debit := func(lot StockLot) *StockDebit {
					return &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
				}
				input := CreateMeal{Name: "Тестовый перекус", Date: "2026-01-05", ConsumedAt: &at, Grams: 200, ProteinMgPer100g: new(5000)}
				var meal Meal
				if mixed {
					result, e := f.store.CreateComponentStockMeal(ctx, owner, "meal", CreateComponentStockMeal{Meal: input, Components: []ComponentStockInput{
						{Name: product.Name, Debit: debit(late), ExpectedRemainingMilli: new(int64(3000))},
						{Name: other.Name, Debit: debit(stable), ExpectedRemainingMilli: new(int64(3000))},
						{Name: "Неизвестный вес"},
					}})
					if e != nil {
						t.Fatal(e)
					}
					meal = result.Meal
				} else {
					input.StockDebit = debit(late)
					meal, err = f.store.CreateStockMeal(ctx, owner, "meal", input)
					if err != nil {
						t.Fatal(err)
					}
				}
				balance := func(lot StockLot, want int64) {
					t.Helper()
					v, e := f.store.StockLot(ctx, owner, lot.ID)
					if e != nil || v.RemainingQuantityMilli != want {
						t.Fatalf("lot %s: got %d, want %d: %v", lot.ID, v.RemainingQuantityMilli, want, e)
					}
				}
				balance(late, 2000)
				edit := CorrectMealTime{Revision: meal.Revision, ConsumedAt: at.Add(-5 * time.Hour)}
				got, err := f.store.CorrectMealTime(ctx, owner, "move", meal.ID, edit)
				if err != nil {
					t.Fatal(err)
				}
				if got.Meal.ID != meal.ID || got.Meal.Revision != 2 || got.Meal.ConsumedAt == nil || !got.Meal.ConsumedAt.Equal(edit.ConsumedAt) || got.Meal.ProteinMg == nil || *got.Meal.ProteinMg != 10000 || len(got.Components) == 0 {
					t.Fatalf("corrected: %+v", got)
				}
				if mixed && (len(got.Components) != 3 || !reflect.DeepEqual(got.Components[1].Debit, debit(stable)) || got.Components[2].Reason != ComponentQuantityUnknown) {
					t.Fatalf("unrelated components changed: %+v", got.Components)
				}
				if n == 1 {
					if got.Components[0].Status != ComponentStockCompleted || !reflect.DeepEqual(got.Components[0].Debit, debit(earlier[0])) {
						t.Fatalf("missing reassignment: %+v", got.Components)
					}
				} else if got.Components[0].Status != ComponentStockPending || got.Components[0].Debit != nil {
					t.Fatalf("guessed replacement: %+v", got.Components)
				}
				replay, err := f.store.CorrectMealTime(ctx, owner, "move", meal.ID, edit)
				if err != nil || !reflect.DeepEqual(replay, got) {
					t.Fatalf("replay: %+v %v", replay, err)
				}
				if _, err := f.store.CorrectMealTime(ctx, owner, "stale", meal.ID, edit); err == nil {
					t.Fatal("stale revision accepted")
				}
				if !mixed && n != 1 {
					state, e := f.store.CompleteStockDebit(ctx, owner, meal.ID, *debit(late))
					if e == nil && state.Status == "completed" {
						t.Fatal("reapplied later purchase")
					}
				}
				balance(late, 3000)
				if mixed {
					balance(stable, 2000)
				} else {
					balance(stable, 3000)
				}
				for _, lot := range earlier {
					if n == 1 {
						balance(lot, 2000)
					} else {
						balance(lot, 3000)
					}
				}
				if err := f.store.Delete(ctx, owner, "remove", meal.ID, 2); err != nil {
					t.Fatal(err)
				}
				for _, lot := range append(earlier, late, stable) {
					balance(lot, 3000)
				}
			})
		}
	}
}

func TestMealTimeCorrectionPreservesHistoryAndLocalDate(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const owner = inventoryOwner
	at := time.Date(2026, 1, 5, 20, 0, 0, 0, time.FixedZone("MSK", 3*3600))
	product, err := f.store.CreateProduct(ctx, owner, "Тестовая упаковка")
	if err != nil {
		t.Fatal(err)
	}
	lot := replacementTestLot(t, f, owner, product.ID, "closed", at.Add(-2*time.Hour))
	meal, err := f.store.CreateStockMeal(ctx, owner, "meal", CreateMeal{
		Name: product.Name, Grams: 100, Date: "2026-01-05", ConsumedAt: &at,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.FinishStockLot(ctx, owner, "finish", lot.ID); err != nil {
		t.Fatal(err)
	}
	edit := CorrectMealTime{Revision: 1, ConsumedAt: time.Date(2026, 1, 4, 1, 0, 0, 123456000, at.Location())}
	if _, err := f.store.CorrectMealTime(ctx, "other-account", "move", meal.ID, edit); err == nil {
		t.Fatal("cross-account correction succeeded")
	}
	got, err := f.store.CorrectMealTime(ctx, owner, "move", meal.ID, edit)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meal.Date != "2026-01-04" || got.Meal.ConsumedAt == nil || !got.Meal.ConsumedAt.Equal(edit.ConsumedAt) || !got.Meal.RecordedAt.Equal(meal.RecordedAt) {
		t.Fatalf("wrong date or timestamp: %+v", got.Meal)
	}
	differentDay := edit
	differentDay.ConsumedAt = edit.ConsumedAt.UTC()
	if _, err := f.store.CorrectMealTime(ctx, owner, "move", meal.ID, differentDay); err != ErrOperationReuse {
		t.Fatalf("different calendar day reused the key: %v", err)
	}
	history, err := f.store.History(ctx, owner, meal.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{meal, got.Meal}) {
		t.Fatalf("time history: %+v, %v", history, err)
	}
	if err := f.store.Delete(ctx, owner, "delete", meal.ID, 2); err != nil {
		t.Fatal(err)
	}
	after, err := f.store.StockLot(ctx, owner, lot.ID)
	if err != nil || after.RemainingQuantityMilli != 0 {
		t.Fatalf("finished lot reopened: %+v %v", after, err)
	}
}

func TestMealTimeCorrectionAcrossPhysicalCount(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, lot, meal := seedStockMealRefinement(t, f, "Тестовая сверка")
	when := lot.ReceivedAt.Add(-time.Hour)
	count := f.count(product.Name, 3000, when)
	after := when.Add(time.Minute)
	result, err := f.store.RefineStockMeal(ctx, inventoryOwner, "refine", meal.ID, RefineStockMeal{
		Revision: meal.Revision, ProductID: product.ID, ConsumedAt: &after,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityUnit: "piece", QuantityMilli: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.expectInventory(product.Name, "piece", "calculated", 2000, 2000, &count)
	before, err := f.store.CorrectMealTime(ctx, inventoryOwner, "earlier", meal.ID, CorrectMealTime{Revision: result.Meal.Revision, ConsumedAt: when.Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &count)
	if err := f.store.Delete(ctx, inventoryOwner, "delete", meal.ID, before.Meal.Revision); err != nil {
		t.Fatal(err)
	}
	f.expectInventory(product.Name, "piece", "confirmed", 3000, 3000, &count)
}
