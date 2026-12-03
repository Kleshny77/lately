package nutrition

import (
	"errors"
	"reflect"
	"testing"
)

func TestRepeatMealKeepsNutritionEvidence(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовое какао")
	if err != nil {
		t.Fatal(err)
	}
	estimate := &ProteinEstimate{ProteinMgPer100g: new(12_000), SourceURL: "https://example.test/estimate"}

	for _, tc := range []struct {
		name      string
		create    CreateMeal
		grams     *int
		exact     *int
		estimated *AmountRange
	}{
		{name: "unknown", create: CreateMeal{Name: "Неизвестный состав"}},
		{name: "known-zero", create: CreateMeal{Name: "Известный ноль", ProteinMgPer100g: new(0)}, exact: new(0)},
		{name: "estimated", create: CreateMeal{Name: "Тестовое какао", ProductID: &product.ID, ProteinEstimate: estimate},
			grams: new(150), estimated: &AmountRange{Min: 18_000, Max: 18_000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.create.Date, tc.create.Grams = "2026-01-02", 100
			source, err := f.store.Create(ctx, inventoryOwner, "original-"+tc.name, tc.create)
			if err != nil {
				t.Fatal(err)
			}
			repeated, err := f.store.RepeatMeal(ctx, inventoryOwner, "repeat-"+tc.name, source.ID, RepeatMeal{
				SourceRevision: source.Revision, Date: "2026-01-03", Grams: tc.grams,
			})
			if err != nil {
				t.Fatal(err)
			}
			grams := source.Grams
			if tc.grams != nil {
				grams = *tc.grams
			}
			if repeated.ID == source.ID || repeated.Revision != 1 || repeated.Date != "2026-01-03" || repeated.Grams != grams ||
				!reflect.DeepEqual(repeated.ProductID, source.ProductID) ||
				!reflect.DeepEqual(repeated.ProteinMgPer100g, source.ProteinMgPer100g) ||
				!reflect.DeepEqual(repeated.ProteinEstimate, source.ProteinEstimate) ||
				!reflect.DeepEqual(repeated.ProteinMg, tc.exact) ||
				!reflect.DeepEqual(repeated.EstimatedProteinMg, tc.estimated) {
				t.Fatalf("unexpected repeat: %+v, source: %+v", repeated, source)
			}
		})
	}

	source := createTestHouseholdMeal(t, f, "household-source",
		testHouseholdMeal("teaspoon", "ложка", 1000, 1000, nil, nil))
	if _, err := f.store.RepeatMeal(ctx, inventoryOwner, "repeat-household", source.ID, RepeatMeal{
		SourceRevision: source.Revision, Date: "2026-01-03", Grams: new(150),
	}); !errors.Is(err, ErrRepeatWeighedMealRequired) {
		t.Fatalf("household repeat: %v", err)
	}
	candidates, err := f.store.ListMealsForDate(ctx, inventoryOwner, source.Date)
	if err != nil || len(candidates.Meals) != 0 || candidates.Truncated {
		t.Fatalf("non-weighed source shown in repeat candidates: %+v: %v", candidates, err)
	}
}
