package nutrition

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testHouseholdMeal(unit, text string, minimum, maximum int64, evidence *HouseholdEvidence, protein *int) CreateHouseholdMeal {
	return CreateHouseholdMeal{
		Name: "Тестовая еда", Date: testPreparedDate, ProteinMgPer100g: protein,
		HouseholdPortion: &HouseholdPortionInput{
			Unit: unit, QuantityMinMilli: minimum, QuantityMaxMilli: maximum, SourceText: text, Evidence: evidence,
		},
	}
}

func testHouseholdEvidence(kind, description string, minimum, maximum int64) *HouseholdEvidence {
	return &HouseholdEvidence{Kind: kind, Description: description, MassPerUnitMilliGrams: AmountRange{Min: minimum, Max: maximum}}
}

func createTestHouseholdMeal(t *testing.T, f *inventoryFixture, operation string, input CreateHouseholdMeal) Meal {
	t.Helper()
	meal, err := f.store.CreateHouseholdMeal(t.Context(), inventoryOwner, operation, input)
	if err != nil || meal.HouseholdPortion == nil || meal.Grams != 0 || meal.ProteinMg != nil {
		t.Fatalf("household meal = %+v: %v", meal, err)
	}
	return meal
}

func expectHouseholdSummary(t *testing.T, f *inventoryFixture, mealCount, proteinCount int64, exact *int64, estimated *AmountRange) {
	t.Helper()
	got, err := f.store.Summary(t.Context(), inventoryOwner, testPreparedDate)
	want := Summary{Date: testPreparedDate, MealCount: mealCount, ProteinCount: proteinCount, KnownProtein: exact, EstimatedProteinMg: estimated}
	if estimated != nil {
		want.TotalProteinMg = new(*estimated)
	}
	if exact != nil {
		if want.TotalProteinMg == nil {
			want.TotalProteinMg = &AmountRange{}
		}
		want.TotalProteinMg.Min += *exact
		want.TotalProteinMg.Max += *exact
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("summary = %+v, want %+v: %v", got, want, err)
	}
}

func TestHouseholdMealLifecycle(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый ингредиент", "g", 2000, time.Now().Add(-time.Hour)), time.Time{})
	if _, err := f.store.Create(ctx, inventoryOwner, "ordinary", CreateMeal{
		Name: "Обычная еда", Date: testPreparedDate, Grams: 100, ProteinMgPer100g: new(12000),
	}); err != nil {
		t.Fatal(err)
	}
	input := testHouseholdMeal("teaspoon", "  две ложки  ", 2000, 2000, testHouseholdEvidence("personal_measure", "  Взвесил одну ложку ", 4000, 5000), new(10000))
	original := createTestHouseholdMeal(t, f, "two-spoons", input)
	wantHousehold := HouseholdPortion{
		HouseholdPortionInput: HouseholdPortionInput{
			Unit: "teaspoon", QuantityMinMilli: 2000, QuantityMaxMilli: 2000, SourceText: "две ложки",
			Evidence: testHouseholdEvidence("personal_measure", "Взвесил одну ложку", 4000, 5000),
		},
		MassStatus: "estimated", MassMilliGrams: &AmountRange{Min: 8000, Max: 10000},
		EstimatedProteinMg: &AmountRange{Min: 800, Max: 1000},
	}
	if !reflect.DeepEqual(original.HouseholdPortion, &wantHousehold) {
		t.Fatalf("estimated portion = %+v", original.HouseholdPortion)
	}
	representation, err := json.Marshal(original)
	if err != nil || strings.Contains(string(representation), `"grams"`) || !strings.Contains(string(representation), `"protein_mg":null`) {
		t.Fatalf("estimated portion used an exact amount: %s: %v", representation, err)
	}
	unknown := createTestHouseholdMeal(t, f, "pinch", testHouseholdMeal("pinch", "щепотка", 1000, 2000, nil, new(10000)))
	if got := unknown.HouseholdPortion; got.MassStatus != "unknown" || got.MassMilliGrams != nil || got.EstimatedProteinMg != nil {
		t.Fatalf("pinch without evidence received estimates: %+v", got)
	}
	zero := createTestHouseholdMeal(t, f, "cube", testHouseholdMeal("cube", "Один кубик", 1000, 1000,
		testHouseholdEvidence("packaging", "Вес одного кубика указан на упаковке", 5000, 5000), new(0)))
	if p := zero.HouseholdPortion; p.MassStatus != "estimated" || !reflect.DeepEqual(p.EstimatedProteinMg, &AmountRange{}) {
		t.Fatalf("known zero not retained as an estimate: %+v", p)
	}
	expectHouseholdSummary(t, f, 4, 1, new(int64(12000)), &AmountRange{Min: 800, Max: 1000})

	normalized := testHouseholdMeal("teaspoon", "две ложки", 2000, 2000, wantHousehold.Evidence, new(10000))
	replay := createTestHouseholdMeal(t, f, "two-spoons", normalized)
	if !reflect.DeepEqual(replay, original) {
		t.Fatalf("idempotent household response = %+v, want %+v", replay, original)
	}
	if _, err := f.store.CreateHouseholdMeal(ctx, inventoryOwner, "ordinary", normalized); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("household creation did not share meal keys: %v", err)
	}
	changed := normalized
	newPortion := *normalized.HouseholdPortion
	newPortion.QuantityMaxMilli = 2500
	changed.HouseholdPortion = &newPortion
	if _, err := f.store.CreateHouseholdMeal(ctx, inventoryOwner, "two-spoons", changed); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed household payload accepted under saved key: %v", err)
	}
	if _, err := f.store.Meal(ctx, "other-owner", original.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner can see the household record: %v", err)
	}
	foreign, err := f.store.CreateHouseholdMeal(ctx, "other-owner", "two-spoons", normalized)
	if err != nil || foreign.ID == original.ID {
		t.Fatalf("household key not isolated by account: %+v: %v", foreign, err)
	}
	otherSummary, err := f.store.Summary(ctx, "other-owner", testPreparedDate)
	if err != nil || otherSummary.MealCount != 1 || otherSummary.KnownProtein != nil ||
		!reflect.DeepEqual(otherSummary.EstimatedProteinMg, &AmountRange{Min: 800, Max: 1000}) {
		t.Fatalf("summary not isolated by account: %+v: %v", otherSummary, err)
	}
	changes, err := f.store.Changes(ctx, inventoryOwner, 0, 10)
	if err != nil || changes.Cursor != 4 || len(changes.Changes) != 4 || !reflect.DeepEqual(changes.Changes[1].Meal, &original) {
		t.Fatalf("sync did not preserve the saved estimate: %+v: %v", changes, err)
	}

	correction := CorrectPortion{Revision: original.Revision, Grams: 9}
	before := snapshotRecoveryRehearsal(t, f.pool)
	if _, err := f.pool.Exec(ctx, `ALTER TABLE meal_changes ADD CONSTRAINT reject_test_revision
		CHECK ((meal->>'revision') IS DISTINCT FROM '2')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Correct(ctx, inventoryOwner, "weigh", original.ID, correction); err == nil {
		t.Fatal("household correction accepted with a failed sync event")
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	expectHouseholdSummary(t, f, 4, 1, new(int64(12000)), &AmountRange{Min: 800, Max: 1000})
	if _, err := f.pool.Exec(ctx, "ALTER TABLE meal_changes DROP CONSTRAINT reject_test_revision"); err != nil {
		t.Fatal(err)
	}

	weighed, err := f.store.Correct(ctx, inventoryOwner, "weigh", original.ID, correction)
	if err != nil || weighed.ID != original.ID || weighed.Date != original.Date || !weighed.RecordedAt.Equal(original.RecordedAt) ||
		weighed.Revision != 2 || weighed.HouseholdPortion != nil || weighed.Grams != 9 || weighed.ProteinMg == nil || *weighed.ProteinMg != 900 {
		t.Fatalf("weighed result = %+v: %v", weighed, err)
	}
	if saved, err := f.store.Correct(ctx, inventoryOwner, "weigh", original.ID, correction); err != nil || !reflect.DeepEqual(saved, weighed) {
		t.Fatalf("ordinary correction replay = %+v: %v", saved, err)
	}
	if saved := createTestHouseholdMeal(t, f, "two-spoons", normalized); !reflect.DeepEqual(saved, original) {
		t.Fatalf("initial household replay changed once weighed: %+v", saved)
	}
	history, err := f.store.History(ctx, inventoryOwner, original.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{original, weighed}) {
		t.Fatalf("weighing did not preserve old evidence: %+v: %v", history, err)
	}
	expectHouseholdSummary(t, f, 4, 2, new(int64(12900)), &AmountRange{})
	for range 2 {
		if err := f.store.Delete(ctx, inventoryOwner, "delete-estimate", zero.ID, zero.Revision); err != nil {
			t.Fatal(err)
		}
	}
	expectHouseholdSummary(t, f, 3, 2, new(int64(12900)), nil)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-weighed", weighed.ID, weighed.Revision); err != nil {
		t.Fatal(err)
	}
	expectHouseholdSummary(t, f, 2, 1, new(int64(12000)), nil)
	expectPreparedLotBalance(t, f.store, lot, 2000)
}

func TestHouseholdMealRoundsExactEstimateAndBoundsMass(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	var capMeal Meal
	for _, test := range []struct {
		key     string
		input   CreateHouseholdMeal
		mass    AmountRange
		protein AmountRange
	}{
		{"half-measure", testHouseholdMeal("teaspoon", "пол-ложки", 500, 500,
			testHouseholdEvidence("reference", "Масса одной меры", 5, 5), new(40000)), AmountRange{Min: 2, Max: 3}, AmountRange{Min: 1, Max: 1}},
		{"small", testHouseholdMeal("pinch", "Крошечная доля щепотки", 1, 1,
			testHouseholdEvidence("estimate", "Очень малая мера", 1, 1), new(100000)), AmountRange{Min: 0, Max: 1}, AmountRange{Min: 0, Max: 1}},
		{"upper-cap", testHouseholdMeal("portion", "Верхняя граница", 1000, 1000,
			testHouseholdEvidence("personal_measure", "Масса одной меры", 100_000_000, 100_000_000), new(100000)),
			AmountRange{Min: 100_000_000, Max: 100_000_000}, AmountRange{Min: 100_000_000, Max: 100_000_000}},
	} {
		meal := createTestHouseholdMeal(t, f, test.key, test.input)
		p := meal.HouseholdPortion
		if p.MassMilliGrams == nil || *p.MassMilliGrams != test.mass ||
			p.EstimatedProteinMg == nil || *p.EstimatedProteinMg != test.protein {
			t.Fatalf("%s wrongly rounded mass or protein: %+v", test.key, p)
		}
		if test.key == "upper-cap" {
			capMeal = meal
		}
	}
	expectHouseholdSummary(t, f, 3, 0, nil, &AmountRange{Min: 100_000_001, Max: 100_000_002})

	before := snapshotRecoveryRehearsal(t, f.pool)
	for _, input := range []CreateHouseholdMeal{
		{Name: "Тестовая еда", Date: testPreparedDate},
		testHouseholdMeal("g", "не бытовая мера", 1000, 1000, nil, nil),
		testHouseholdMeal("pinch", " ", 1000, 1000, nil, nil),
		testHouseholdMeal("pinch", "\x00", 1000, 1000, nil, nil),
		testHouseholdMeal("cup", strings.Repeat("а", 501), 1000, 1000, nil, nil),
		testHouseholdMeal("ml", "Больше чем можно", 1, 100_000_001, nil, nil),
		testHouseholdMeal("ml", "Нулевая мера", 0, 1000, nil, nil),
		testHouseholdMeal("teaspoon", "Обратные границы", 2000, 1000, nil, nil),
		testHouseholdMeal("cube", "Кубик", 1000, 1000, testHouseholdEvidence("arbitrary", "Источника нет", 1, 1), nil),
		testHouseholdMeal("cube", "Кубик", 1000, 1000, testHouseholdEvidence("packaging", "  ", 1, 1), nil),
		testHouseholdMeal("cube", "Кубик", 1000, 1000, testHouseholdEvidence("packaging", strings.Repeat("а", 301), 1, 1), nil),
		testHouseholdMeal("cube", "Кубик", 1000, 1000, testHouseholdEvidence("packaging", "Вес с упаковки", 10, 9), nil),
		testHouseholdMeal("portion", "Выше максимума", 1, 100_000_000,
			testHouseholdEvidence("personal_measure", "Взвесил", 1, 100_000_000), new(100_000)),
		testHouseholdMeal("portion", "Выше максимума на дробь", 1001, 1001,
			testHouseholdEvidence("personal_measure", "Взвесил", 99_900_100, 99_900_100), new(100_000)),
	} {
		if meal, err := f.store.CreateHouseholdMeal(ctx, inventoryOwner, "invalid", input); meal.ID != "" ||
			!errors.Is(err, InvalidStockInput{Field: "household_portion"}) {
			t.Fatalf("invalid household input accepted: %+v: %v", meal, err)
		}
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	if err := f.store.Delete(ctx, inventoryOwner, "remove-upper-cap", capMeal.ID, capMeal.Revision); err != nil {
		t.Fatal(err)
	}
	expectHouseholdSummary(t, f, 2, 0, nil, &AmountRange{Min: 1, Max: 2})

	boundary := testHouseholdMeal("piece", strings.Repeat("а", 500), 1000, 1000,
		testHouseholdEvidence("packaging", strings.Repeat("я", 300), 5, 5), nil)
	boundary.Name = strings.Repeat("а", 160)
	meal := createTestHouseholdMeal(t, f, "unicode-boundary", boundary)
	if meal.Name != boundary.Name || !reflect.DeepEqual(meal.HouseholdPortion.Evidence, boundary.HouseholdPortion.Evidence) ||
		meal.HouseholdPortion.SourceText != boundary.HouseholdPortion.SourceText {
		t.Fatalf("valid Unicode boundary input changed: %+v", meal)
	}
}

func TestHouseholdMealUsesOnlySelectedCompositionEvidence(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, _ := preparedProteinIngredient(t, f, "Тестовый продукт", "g")
	valid := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(15_000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	incompatible := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", Range: &ProductNutrientRange{MinMilli: 1000, MaxMilli: 3000}, Unit: "g", BasisMilli: 50_000, BasisUnit: "g",
	})
	input := testHouseholdMeal("cube", "один кубик", 1000, 1000, testHouseholdEvidence("packaging", "Вес одного кубика", 5000, 5000), nil)
	input.CompositionVersionID = &valid.ID
	meal := createTestHouseholdMeal(t, f, "selected-label", input)
	p := meal.HouseholdPortion
	if p.EstimatedProteinMg == nil || *p.EstimatedProteinMg != (AmountRange{Min: 750, Max: 750}) ||
		meal.CompositionVersionID == nil || *meal.CompositionVersionID != valid.ID ||
		meal.ProteinMgPer100g == nil || *meal.ProteinMgPer100g != 15_000 {
		t.Fatalf("selected composition was not used: %+v", meal)
	}
	input.CompositionVersionID = new(strings.ToUpper(valid.ID))
	if replay := createTestHouseholdMeal(t, f, "selected-label", input); !reflect.DeepEqual(replay, meal) {
		t.Fatalf("composition UUID replay changed response: %+v", replay)
	}
	if _, err := f.store.CreateHouseholdMeal(ctx, "other-owner", "foreign-version", input); !errors.Is(err, ErrProductCompositionNotFound) {
		t.Fatalf("foreign composition is accessible: %v", err)
	}
	input.CompositionVersionID = &incompatible.ID
	ranged := createTestHouseholdMeal(t, f, "ranged-label", input)
	if ranged.HouseholdPortion.MassMilliGrams == nil || ranged.HouseholdPortion.EstimatedProteinMg != nil || ranged.ProteinMgPer100g != nil {
		t.Fatalf("incompatible composition supplied a precise concentration: %+v", ranged)
	}
	input.CompositionVersionID = new("ac287016-4f2b-4b15-8b44-80394af36c33")
	if _, err := f.store.CreateHouseholdMeal(ctx, inventoryOwner, "missing-version", input); !errors.Is(err, ErrProductCompositionNotFound) {
		t.Fatalf("missing composition was accepted: %v", err)
	}
	input.ProteinMgPer100g = new(15000)
	if _, err := f.store.CreateHouseholdMeal(ctx, inventoryOwner, "two-sources", input); !errors.Is(err, ErrMealProteinConflict) {
		t.Fatalf("manual density and selected composition accepted together: %v", err)
	}
	expectHouseholdSummary(t, f, 2, 0, nil, &AmountRange{Min: 750, Max: 750})
}
