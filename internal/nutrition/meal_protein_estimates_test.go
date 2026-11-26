package nutrition

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"lately/internal/packagelabel"
)

func productProteinPoint(amount int64, unit string) ProductNutrientInput {
	return ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: &amount, Unit: unit, BasisMilli: proteinBasisMilliGrams, BasisUnit: "g",
	}
}

func TestProductMealProteinEstimateSurvivesCorrectionAndConfirmsOnce(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	input := CreateMeal{Name: "Какао", Date: testPreparedDate, Grams: 150, ProductID: &product.ID,
		ProteinEstimate: &ProteinEstimate{ProteinMgPer100g: new(12000), SourceURL: "https://example.test/reference"}}
	initial, err := f.store.Create(ctx, inventoryOwner, "estimated", input)
	if err != nil || initial.ProductID == nil || *initial.ProductID != product.ID ||
		!reflect.DeepEqual(initial.ProteinEstimate, input.ProteinEstimate) || initial.ProteinMg != nil ||
		initial.ProteinMgPer100g != nil || !reflect.DeepEqual(initial.EstimatedProteinMg, &AmountRange{Min: 18_000, Max: 18_000}) {
		t.Fatalf("initial weighted estimate = %+v: %v", initial, err)
	}

	householdInput := testHouseholdMeal("cup", "две чашки", 2000, 2000,
		testHouseholdEvidence("personal_measure", "Тестовый вес чашки", 10_000, 15_000), nil)
	householdInput.ProductID = &product.ID
	householdInput.ProteinEstimate = &ProteinEstimate{ProteinMgPer100g: new(10000), SourceURL: "https://example.test/household"}
	household := createTestHouseholdMeal(t, f, "linked-household", householdInput)
	if household.EstimatedProteinMg != nil || household.ProteinMg != nil || household.ProteinEstimate == nil ||
		!reflect.DeepEqual(household.HouseholdPortion.EstimatedProteinMg, &AmountRange{Min: 2000, Max: 3000}) {
		t.Fatalf("household estimate = %+v", household)
	}
	corrected, err := f.store.Correct(ctx, inventoryOwner, "correct-estimated", initial.ID, CorrectPortion{Revision: initial.Revision, Grams: 75})
	if err != nil || corrected.Revision != 2 || corrected.Grams != 75 ||
		!reflect.DeepEqual(corrected.EstimatedProteinMg, &AmountRange{Min: 9000, Max: 9000}) {
		t.Fatalf("corrected estimated weight = %+v: %v", corrected, err)
	}
	unknown, err := f.store.Create(ctx, inventoryOwner, "unknown-product", CreateMeal{
		Name: "Ещё какао", Date: testPreparedDate, Grams: 20, ProductID: &product.ID,
	})
	if err != nil || unknown.ProteinEstimate != nil || unknown.ProteinMg != nil {
		t.Fatalf("unknown linked meal = %+v: %v", unknown, err)
	}
	manual, err := f.store.Create(ctx, inventoryOwner, "manual-density", CreateMeal{
		Name: "Ручная запись", Date: testPreparedDate, Grams: 25, ProteinMgPer100g: new(4000),
	})
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := f.store.Create(ctx, inventoryOwner, "delete-target", input)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete-estimate", deleted.ID, deleted.Revision); err != nil {
		t.Fatal(err)
	}
	expectHouseholdSummary(t, f, 4, 1, new(int64(1000)), &AmountRange{Min: 11_000, Max: 12_000})
	before, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil {
		t.Fatal(err)
	}

	ranged, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "protein-range", ProductCompositionInput{
		SourceURL: "https://example.test/partial", Nutrients: []ProductNutrientInput{
			{NutrientCode: "protein", Range: &ProductNutrientRange{MinMilli: 10000, MaxMilli: 20000},
				Unit: "g", BasisMilli: proteinBasisMilliGrams, BasisUnit: "g"},
		},
	})
	if err != nil || ranged.ID == "" {
		t.Fatalf("valid non-point composition = %+v: %v", ranged, err)
	}
	afterRange, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(afterRange, before) {
		t.Fatalf("range confirmed pending meals: %+v: %v", afterRange, err)
	}
	confirmation := ProductCompositionInput{SourceURL: "https://example.test/label", Nutrients: []ProductNutrientInput{
		productProteinPoint(20_000_000, "mg"),
		{NutrientCode: "fiber", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: proteinBasisMilliGrams, BasisUnit: "g"},
	}}
	confirmed, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "point-protein", confirmation)
	if err != nil || confirmed.ID == "" {
		t.Fatalf("confirm point = %+v: %v", confirmed, err)
	}
	snapshot, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || snapshot.Cursor != before.Cursor+3 {
		t.Fatalf("confirmation must produce exactly 3 meal changes: %+v: %v", snapshot, err)
	}
	page, err := f.store.Changes(ctx, inventoryOwner, before.Cursor, 20)
	if err != nil || len(page.Changes) != 3 || page.Cursor != snapshot.Cursor {
		t.Fatalf("confirmed sync changes = %+v: %v", page, err)
	}
	var order []string
	for _, change := range page.Changes {
		order = append(order, change.MealID)
		if change.Kind != syncUpsert || change.Meal == nil || change.Meal.ProductID == nil ||
			*change.Meal.ProductID != product.ID || change.Meal.CompositionVersionID == nil ||
			*change.Meal.CompositionVersionID != confirmed.ID || change.Meal.ProteinEstimate != nil {
			t.Fatalf("confirmed sync change = %+v", change)
		}
	}
	if !slices.IsSorted(order) {
		t.Fatalf("non-deterministic confirmation change order: %v", order)
	}

	weight, err := f.store.Meal(ctx, inventoryOwner, initial.ID)
	if err != nil || weight.EstimatedProteinMg != nil || !reflect.DeepEqual(weight.ProteinMg, new(15_000)) ||
		weight.Grams != corrected.Grams || weight.Date != corrected.Date || !weight.RecordedAt.Equal(corrected.RecordedAt) ||
		weight.Revision != 3 {
		t.Fatalf("confirmation changed the measured record incorrectly: %+v: %v", weight, err)
	}
	estimated, err := f.store.Meal(ctx, inventoryOwner, household.ID)
	if err != nil || estimated.ProteinMg != nil || estimated.ProteinEstimate != nil || estimated.EstimatedProteinMg != nil ||
		estimated.Revision != 2 || !reflect.DeepEqual(estimated.HouseholdPortion.EstimatedProteinMg, &AmountRange{Min: 4000, Max: 6000}) {
		t.Fatalf("confirmation changed household measure incorrectly: %+v: %v", estimated, err)
	}
	updatedUnknown, err := f.store.Meal(ctx, inventoryOwner, unknown.ID)
	if err != nil || !reflect.DeepEqual(updatedUnknown.ProteinMg, new(4000)) {
		t.Fatalf("unknown meal stayed unknown: %+v: %v", updatedUnknown, err)
	}
	if same, err := f.store.Meal(ctx, inventoryOwner, manual.ID); err != nil || !reflect.DeepEqual(same, manual) {
		t.Fatalf("manual meal changed during confirmation: %+v: %v", same, err)
	}
	var deletedRevision int64
	if err := f.pool.QueryRow(ctx, "SELECT revision FROM meals WHERE id=$1 AND deleted_at IS NOT NULL", deleted.ID).Scan(&deletedRevision); err != nil ||
		deletedRevision != deleted.Revision+1 {
		t.Fatalf("deleted meal had a confirmation revision %d: %v", deletedRevision, err)
	}
	history, err := f.store.History(ctx, inventoryOwner, initial.ID)
	if err != nil || !reflect.DeepEqual(history, []Meal{initial, corrected, weight}) {
		t.Fatalf("confirmation history = %+v: %v", history, err)
	}
	expectHouseholdSummary(t, f, 4, 3, new(int64(20_000)), &AmountRange{Min: 4000, Max: 6000})
	if summary, err := f.store.Summary(ctx, inventoryOwner, testPreparedDate); err != nil ||
		!reflect.DeepEqual(summary.TotalProteinMg, &AmountRange{Min: 24_000, Max: 26_000}) {
		t.Fatalf("mixed confirmed total = %+v: %v", summary, err)
	}

	// Stored snapshots must be independent of later confirmations and fingerprints must ignore list order.
	replay, err := f.store.Create(ctx, inventoryOwner, "estimated", input)
	if err != nil || !reflect.DeepEqual(replay, initial) {
		t.Fatalf("create replay rewrote original estimate: %+v: %v", replay, err)
	}
	slices.Reverse(confirmation.Nutrients)
	confirmation.Nutrients[0].SourceURL = confirmation.SourceURL
	repeated, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "point-protein", confirmation)
	if err != nil || !reflect.DeepEqual(repeated, confirmed) {
		t.Fatalf("confirmation did not replay original version: %+v: %v", repeated, err)
	}
	confirmation.SourceURL = "https://example.test/different"
	confirmation.Nutrients[0].SourceURL = ""
	if _, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "point-protein", confirmation); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("different confirmation with same key: %v", err)
	}
	afterReplay, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(afterReplay, snapshot) {
		t.Fatalf("confirmation replay changed synced state: %+v: %v", afterReplay, err)
	}
}

func TestProductMealUsesPublishedProteinAndLatestCompatibleConfirmation(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	other := createReadingTestProduct(t, f, inventoryOwner, searchTestIdentity("Другой продукт"))
	foreign := createReadingTestProduct(t, f, "other-owner", &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	source := testExternalNutrientSource{supported: []string{"protein"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("protein", 0)), nil
	}}
	requireExternalSearchProcessed(t, f.store, source, true)
	input := CreateMeal{Name: "Связанный продукт", Date: testPreparedDate, Grams: 20, ProductID: &product.ID}
	estimated, err := f.store.Create(ctx, inventoryOwner, "external-zero", input)
	if err != nil || estimated.ProteinEstimate == nil || !reflect.DeepEqual(estimated.ProteinEstimate.ProteinMgPer100g, new(0)) ||
		estimated.ProteinMg != nil || !reflect.DeepEqual(estimated.EstimatedProteinMg, &AmountRange{}) {
		t.Fatalf("published point zero is not used as an estimate: %+v: %v", estimated, err)
	}
	if summary, err := f.store.Summary(ctx, inventoryOwner, testPreparedDate); err != nil || summary.KnownProtein != nil ||
		!reflect.DeepEqual(summary.TotalProteinMg, &AmountRange{}) || !reflect.DeepEqual(summary.EstimatedProteinMg, &AmountRange{}) {
		t.Fatalf("published zero lost in summary: %+v: %v", summary, err)
	}
	input.ProductID = &other.ID
	unmatched, err := f.store.Create(ctx, inventoryOwner, "other-product", input)
	if err != nil || unmatched.ProteinEstimate != nil || unmatched.ProteinMg != nil {
		t.Fatalf("other product borrowed estimate: %+v: %v", unmatched, err)
	}
	input.ProductID = &foreign.ID
	if _, err := f.store.Create(ctx, inventoryOwner, "foreign-product", input); !errors.Is(err, ErrProductNotFound) {
		t.Fatalf("foreign product accepted in meal: %v", err)
	}
	if _, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, foreign.ID, "foreign-composition", ProductCompositionInput{
		SourceURL: "https://example.test/foreign", Nutrients: []ProductNutrientInput{productProteinPoint(5000, "g")},
	}); !errors.Is(err, ErrProductNotFound) {
		t.Fatalf("foreign product confirmed: %v", err)
	}

	accepted, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/accepted", Nutrients: []ProductNutrientInput{productProteinPoint(5000, "g")},
	})
	if err != nil {
		t.Fatal(err)
	}
	pinInput := input
	pinInput.ProductID = nil
	pinInput.CompositionVersionID = &accepted.ID
	pinned, err := f.store.Create(ctx, inventoryOwner, "legacy-pin", pinInput)
	if err != nil || !reflect.DeepEqual(pinned.ProteinMg, new(1000)) {
		t.Fatalf("legacy composition pin = %+v: %v", pinned, err)
	}
	newer, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/newer", Nutrients: []ProductNutrientInput{productProteinPoint(8000, "g")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The newest composition is valid, but its protein amount is physically incompatible with 100 g.
	if _, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/bad-point", Nutrients: []ProductNutrientInput{productProteinPoint(100_001, "g")},
	}); err != nil {
		t.Fatal(err)
	}
	input.ProductID = &product.ID
	input.ProteinEstimate = &ProteinEstimate{ProteinMgPer100g: new(3000), SourceURL: "https://example.test/analogue"}
	latest, err := f.store.Create(ctx, inventoryOwner, "latest-compatible", input)
	if err != nil || latest.CompositionVersionID == nil || *latest.CompositionVersionID != newer.ID || latest.ProteinEstimate != nil ||
		!reflect.DeepEqual(latest.ProteinMg, new(1600)) {
		t.Fatalf("new product meal ignored compatible confirmed point: %+v: %v", latest, err)
	}
	old, err := f.store.Meal(ctx, inventoryOwner, estimated.ID)
	if err != nil || old.CompositionVersionID == nil || *old.CompositionVersionID != accepted.ID ||
		!reflect.DeepEqual(old.ProteinMg, new(1000)) || old.Revision != 2 {
		t.Fatalf("new confirmations rewrote a formerly pending but now confirmed entry: %+v: %v", old, err)
	}
	if same, err := f.store.Meal(ctx, inventoryOwner, pinned.ID); err != nil || !reflect.DeepEqual(same, pinned) {
		t.Fatalf("new confirmations rewrote an explicitly pinned legacy entry: %+v: %v", same, err)
	}
}

func TestProductMealUsesOnlyUnambiguousPublishedPackagePoint(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	label := testPackageReading()
	label.Panels = []packagelabel.Panel{
		{Side: "back", SourceURL: "https://example.test/label-back", Text: "На 100 г\nБелки: 5,2 г"},
		{Side: "side", SourceURL: "https://example.test/label-side", Text: "На 100 г\nБелки: 5200 мг"},
		{Side: "front", SourceURL: "https://example.test/label-front", Text: "На 100 г\nБелки: 3–4 г"},
	}
	first, err := f.store.RecordPackageReading(ctx, inventoryOwner, "label", product.ID, label)
	if err != nil {
		t.Fatal(err)
	}
	requireSearchProcessed(t, f.store, true)
	if search := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); search.PackageReadingID == nil || *search.PackageReadingID != first.ID {
		t.Fatalf("package reading not published: %+v", search)
	}
	input := CreateMeal{Name: product.Name, Date: testPreparedDate, Grams: 50, ProductID: &product.ID}
	pending, err := f.store.Create(ctx, inventoryOwner, "from-label", input)
	if err != nil || pending.ProteinMg != nil || pending.CompositionVersionID != nil ||
		!reflect.DeepEqual(pending.ProteinEstimate, &ProteinEstimate{ProteinMgPer100g: new(5200), SourceURL: label.Panels[0].SourceURL}) ||
		!reflect.DeepEqual(pending.EstimatedProteinMg, &AmountRange{Min: 2600, Max: 2600}) {
		t.Fatalf("package claims did not remain an estimate with panel provenance: %+v: %v", pending, err)
	}
	label.PackageRevision = "противоречивая редакция"
	label.Panels[1].Text = "На 100 г\nБелки: 5200,1 мг"
	conflict, err := f.store.RecordPackageReading(ctx, inventoryOwner, "conflicting-label", product.ID, label)
	if err != nil {
		t.Fatal(err)
	}
	requireSearchProcessed(t, f.store, true)
	if search := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); search.PackageReadingID == nil || *search.PackageReadingID != conflict.ID {
		t.Fatalf("conflicting package reading not published: %+v", search)
	}
	if meal, err := f.store.Create(ctx, inventoryOwner, "from-conflicting-label", input); err != nil ||
		meal.ProteinEstimate != nil || meal.EstimatedProteinMg != nil {
		t.Fatalf("disagreement hidden by rounding created an estimate: %+v: %v", meal, err)
	}
	input.ProteinEstimate = &ProteinEstimate{ProteinMgPer100g: new(2000), SourceURL: "https://example.test/analogue"}
	if meal, err := f.store.Create(ctx, inventoryOwner, "analogue", input); err != nil ||
		!reflect.DeepEqual(meal.ProteinEstimate, input.ProteinEstimate) {
		t.Fatalf("supplied analogue not used: %+v: %v", meal, err)
	}
}

func TestProductMealCreationAndConfirmationSerialize(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	mealInput := CreateMeal{Name: product.Name, Date: testPreparedDate, Grams: 50, ProductID: &product.ID}
	compositionInput := ProductCompositionInput{
		SourceURL: "https://example.test/lab", Nutrients: []ProductNutrientInput{productProteinPoint(5000, "g")},
	}
	oversized := compositionInput
	oversized.SourceURL = "https://example.test/" + strings.Repeat("a", maxProteinSourceURLLength)
	if _, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "too-long-confirmation", oversized); !errors.Is(err, ErrInvalidProductComposition) {
		t.Fatalf("confirmation accepted overlong source URL: %v", err)
	}
	confirmDone := make(chan error, 1)
	go func() {
		_, err := f.store.ConfirmProductComposition(ctx, inventoryOwner, product.ID, "concurrent-confirmation", compositionInput)
		confirmDone <- err
	}()
	meal, mealErr := f.store.Create(ctx, inventoryOwner, "concurrent-create", mealInput)
	confirmErr := <-confirmDone
	if mealErr != nil || confirmErr != nil {
		t.Fatalf("create=%v, confirmation=%v", mealErr, confirmErr)
	}
	current, err := f.store.Meal(ctx, inventoryOwner, meal.ID)
	if err != nil || current.CompositionVersionID == nil || !reflect.DeepEqual(current.ProteinMg, new(2500)) {
		t.Fatalf("concurrent creation missed confirmation: %+v: %v", current, err)
	}
}
