package nutrition

import (
	"math"
	"reflect"
	"strconv"
	"testing"
	"time"
)

func preparedProteinIngredient(t *testing.T, f *inventoryFixture, name, unit string) (Product, StockDebit) {
	t.Helper()
	ctx := t.Context()
	identity := &ProductIdentity{Variant: &ProductVariant{
		Brand: "Тестовая марка", Name: name, PackageQuantityMilli: 3000, PackageUnit: unit,
	}}
	product, err := f.store.CreateProductCard(ctx, inventoryOwner, CreateProduct{Name: name, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	f.receipts++
	receipt, created, err := f.store.CreateReceipt(ctx, inventoryOwner, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: strconv.Itoa(f.receipts), FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []ReceiptItem{{Name: name, QuantityMilli: 3000, QuantityUnit: unit, Identity: identity}},
	})
	if err != nil || !created || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
		t.Fatalf("recipe receipt does not confirm the product: %+v created=%t: %v", receipt, created, err)
	}
	lot := f.receive(inventoryOwner, receipt, time.Time{})
	return product, StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: unit}
}

func prepareProteinComposition(t *testing.T, f *inventoryFixture, product Product, nutrient ProductNutrientInput) ProductComposition {
	t.Helper()
	version, err := f.store.RecordProductComposition(t.Context(), inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/label", Nutrients: []ProductNutrientInput{nutrient},
	})
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func TestPreparedProteinConvertsEachBasisAndRoundsOnce(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	grain, grainDebit := preparedProteinIngredient(t, f, "Тестовая крупа", "g")
	milk, milkDebit := preparedProteinIngredient(t, f, "Тестовое молоко", "ml")
	unit, unitDebit := preparedProteinIngredient(t, f, "Тестовый ингредиент поштучно", "piece")
	prepareProteinComposition(t, f, grain, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(1001)), Unit: "g", BasisMilli: 2000, BasisUnit: "g",
	})
	prepareProteinComposition(t, f, milk, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(1000)), Unit: "mg", BasisMilli: 2000, BasisUnit: "ml",
	})
	prepareProteinComposition(t, f, unit, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(1_500_000)), Unit: "ug", BasisMilli: 3000, BasisUnit: "piece",
	})
	batch := preparedTestBatch(t, f, "cook", nil, grainDebit, milkDebit, unitDebit)
	all := recordTestPortion(t, f, batch, "eat-all", testPortion("whole", 1, 1))
	// 500.5 + 0.5 + 0.5 = 501.5 mg, rounded once to 502.
	if all.Grams != 0 || all.ProteinMgPer100g != nil || all.ProteinMg == nil || *all.ProteinMg != 502 {
		t.Fatalf("complete portion protein = %+v", all)
	}
	another := preparedTestBatch(t, f, "cook-again", nil, grainDebit, milkDebit, unitDebit)
	third := recordTestPortion(t, f, another, "eat-third", testPortion("whole", 1, 3))
	if third.ProteinMg == nil || *third.ProteinMg != 167 {
		t.Fatalf("fractional portion protein = %+v", third)
	}
	if _, err := f.store.Create(ctx, inventoryOwner, "weighed-meal", CreateMeal{
		Name: "Обычная еда", Date: testPreparedDate, Grams: 100, ProteinMgPer100g: new(7500),
	}); err != nil {
		t.Fatal(err)
	}
	prepareProteinComposition(t, f, grain, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 2000, BasisUnit: "g",
	})
	saved, err := f.store.Meal(ctx, inventoryOwner, all.ID)
	if err != nil || !reflect.DeepEqual(saved, all) {
		t.Fatalf("new composition changed saved portion: %+v: %v", saved, err)
	}
	summary, err := f.store.Summary(ctx, inventoryOwner, testPreparedDate)
	if err != nil || summary.MealCount != 3 || summary.ProteinCount != 3 || summary.KnownProtein == nil || *summary.KnownProtein != 8169 {
		t.Fatalf("mixed nutrition summary = %+v: %v", summary, err)
	}

	noProduct := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Без карточки", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	partial := preparedTestBatch(t, f, "cook-partial-evidence", nil, milkDebit,
		StockDebit{LotID: noProduct.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	if meal := recordTestPortion(t, f, partial, "eat-partial-evidence", testPortion("whole", 1, 1)); meal.ProteinMg != nil {
		t.Fatalf("a missing ingredient must not leave a partial protein total: %+v", meal)
	}
}

func TestPreparedProteinUsesLatestCompatiblePointForEveryIngredient(t *testing.T) {
	for _, test := range []struct {
		name   string
		latest ProductNutrientInput
		wantMg *int
	}{
		{"known zero", ProductNutrientInput{NutrientCode: "protein", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 1000, BasisUnit: "ml"}, new(0)},
		{"range", ProductNutrientInput{NutrientCode: "protein", Range: &ProductNutrientRange{MinMilli: 1, MaxMilli: 2}, Unit: "g", BasisMilli: 1000, BasisUnit: "ml"}, nil},
		{"different basis", ProductNutrientInput{NutrientCode: "protein", AmountMilli: new(int64(5)), Unit: "g", BasisMilli: 1000, BasisUnit: "g"}, nil},
		{"different unit", ProductNutrientInput{NutrientCode: "protein", AmountMilli: new(int64(5)), Unit: "kcal", BasisMilli: 1000, BasisUnit: "ml"}, nil},
		{"no protein in version", ProductNutrientInput{NutrientCode: "energy", AmountMilli: new(int64(5)), Unit: "kcal", BasisMilli: 1000, BasisUnit: "ml"}, nil},
		{"too much protein", ProductNutrientInput{NutrientCode: "protein", AmountMilli: new(int64(math.MaxInt64)), Unit: "g", BasisMilli: 1, BasisUnit: "ml"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			raw, debit := preparedProteinIngredient(t, f, "Тестовый напиток", "ml")
			prior := prepareProteinComposition(t, f, raw, ProductNutrientInput{
				NutrientCode: "protein", AmountMilli: new(int64(7500)), Unit: "g", BasisMilli: 1000, BasisUnit: "ml",
			})
			if _, err := f.pool.Exec(ctx, `UPDATE food_product_composition_versions SET recorded_at=statement_timestamp()-interval '1 hour'
				WHERE account_id=$1 AND id=$2`, inventoryOwner, prior.ID); err != nil {
				t.Fatal(err)
			}
			prepareProteinComposition(t, f, raw, test.latest)
			batch := preparedTestBatch(t, f, "cook", nil, debit)
			meal := recordTestPortion(t, f, batch, "eat", testPortion("whole", 1, 2))
			if !reflect.DeepEqual(meal.ProteinMg, test.wantMg) {
				t.Fatalf("protein used the old version or incompatible data: %+v", meal)
			}
			summary, err := f.store.Summary(ctx, inventoryOwner, testPreparedDate)
			if err != nil || summary.MealCount != 1 {
				t.Fatalf("summary = %+v: %v", summary, err)
			}
			if test.wantMg == nil && (summary.KnownProtein != nil || summary.ProteinCount != 0) {
				t.Fatalf("unknown protein was counted in the day: %+v", summary)
			}
			if test.wantMg != nil && (summary.KnownProtein == nil || *summary.KnownProtein != int64(*test.wantMg) || summary.ProteinCount != 1) {
				t.Fatalf("known zero was lost from the day: %+v", summary)
			}
		})
	}
}
