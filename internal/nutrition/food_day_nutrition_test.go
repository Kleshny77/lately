package nutrition

import (
	"errors"
	"reflect"
	"testing"
)

func TestFoodDayNutritionKeepsKnownZeroAndMissingSeparate(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const date = "2026-12-10"
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый продукт")
	if err != nil {
		t.Fatal(err)
	}
	composition, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []ProductNutrientInput{
			{NutrientCode: "energy", AmountMilli: new(int64(100000)), Unit: "kcal", BasisMilli: 100000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	known, err := f.store.Create(ctx, inventoryOwner, "coverage-known", CreateMeal{
		Name: "Известное блюдо", Date: date, Grams: 50, CompositionVersionID: &composition.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := f.store.Create(ctx, inventoryOwner, "coverage-unknown", CreateMeal{
		Name: "Неизвестный состав", Date: date, Grams: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	overview, got, err := f.store.ReadWakeFoodDayWithNutrition(ctx, inventoryOwner, date)
	if err != nil {
		t.Fatal(err)
	}
	wantMissing := []FoodDayMissingMeal{{ID: unknown.ID, Name: unknown.Name}}
	if got.Date != date || got.Period != WakeFoodDayRecordedDate || got.MealCount != 2 || overview.Summary.MealCount != 2 ||
		!reflect.DeepEqual(got.EnergyKcal, FoodDayNutrientCoverage{Known: new("50"), Missing: wantMissing}) ||
		!reflect.DeepEqual(got.FatG, FoodDayNutrientCoverage{Known: new("0"), Missing: wantMissing}) ||
		got.CarbohydrateG.Known != nil || len(got.CarbohydrateG.Missing) != 2 || got.ProteinMg.Known != nil {
		t.Fatalf("nutrition overview = %+v, legacy overview = %+v", got, overview)
	}
	if bulk, err := f.store.ReadMealsFoodDayNutrition(ctx, inventoryOwner, []string{unknown.ID, known.ID, known.ID}); err != nil ||
		!reflect.DeepEqual(bulk, []FoodDayNutrition{got}) {
		t.Fatalf("batch nutrition = %+v, want one shared total %+v, err=%v", bulk, got, err)
	}
	if bulk, err := f.store.ReadMealsFoodDayNutrition(ctx, inventoryOwner, []string{known.ID, "00000000-0000-0000-0000-000000000001"}); !errors.Is(err, ErrNotFound) || bulk != nil {
		t.Fatalf("batch with missing meal = %+v, err=%v", bulk, err)
	}
	got.MealBasis = WakeFoodDayRecordedDate
	if same, err := f.store.ReadMealsFoodDayNutrition(ctx, inventoryOwner, []string{known.ID}); err != nil || !reflect.DeepEqual([]FoodDayNutrition{got}, same) {
		t.Fatalf("nutrition from meal = %+v, want %+v, err=%v", same, got, err)
	}
	if _, err := f.store.ReadMealsFoodDayNutrition(ctx, "other-account", []string{known.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign meal error = %v", err)
	}
}

func TestFoodDayNutritionPeriodReportsActualMealBases(t *testing.T) {
	rows := map[string]WakeFoodDayMeal{
		"one":   {Basis: WakeFoodDayDefault},
		"two":   {Basis: WakeFoodDayRecordedDate},
		"three": {Basis: WakeFoodDayConfirmedWake},
		"four":  {Basis: WakeFoodDayDefault},
	}
	basis, all := foodDayNutritionPeriod(rows)
	want := []WakeFoodDayBasis{WakeFoodDayConfirmedWake, WakeFoodDayDefault, WakeFoodDayRecordedDate}
	if basis != FoodDayNutritionMixed || !reflect.DeepEqual(all, want) {
		t.Fatalf("mixed period = %q %+v, want mixed %+v", basis, all, want)
	}
	delete(rows, "two")
	delete(rows, "three")
	basis, all = foodDayNutritionPeriod(rows)
	if basis != WakeFoodDayDefault || !reflect.DeepEqual(all, []WakeFoodDayBasis{WakeFoodDayDefault}) {
		t.Fatalf("fallback period = %q %+v", basis, all)
	}
	basis, all = foodDayNutritionPeriod(nil)
	if basis != WakeFoodDayRecordedDate || all == nil || len(all) != 0 {
		t.Fatalf("empty period = %q %+v", basis, all)
	}
}
