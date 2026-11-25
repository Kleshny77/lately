package nutrition

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestMealCompositionProteinCoverage(t *testing.T) {
	ctx := t.Context()
	store := NewStore(openNutritionTestPool(t, ctx))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const account = "composition-meal-owner"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	product, err := store.CreateProduct(ctx, account, "Test yogurt")
	if err != nil {
		t.Fatal(err)
	}
	zero, inMilligrams, outOfRange := int64(0), int64(12_000_500), int64(math.MaxInt64)
	for index, scenario := range []struct {
		name       string
		code       string
		unit       string
		basisUnit  string
		amount     *int64
		bounds     *ProductNutrientRange
		wantKnown  bool
		wantAmount int
	}{
		{name: "known zero", code: "protein", unit: "g", basisUnit: "g", amount: &zero, wantKnown: true},
		{name: "milligrams", code: "protein", unit: "mg", basisUnit: "g", amount: &inMilligrams, wantKnown: true, wantAmount: 12_001},
		{name: "unknown", code: "protein", unit: "g", basisUnit: "g"},
		{name: "range", code: "protein", unit: "g", basisUnit: "g", bounds: &ProductNutrientRange{MinMilli: 11_000, MaxMilli: 13_000}},
		{name: "different nutrient", code: "fiber", unit: "g", basisUnit: "g", amount: &zero},
		{name: "non-mass basis", code: "protein", unit: "g", basisUnit: "ml", amount: &zero},
		{name: "unsupported unit", code: "protein", unit: "ug", basisUnit: "g", amount: &zero},
		{name: "unphysical amount", code: "protein", unit: "mg", basisUnit: "g", amount: &outOfRange},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			version, err := store.RecordProductComposition(ctx, account, product.ID, ProductCompositionInput{
				SourceURL: "https://example.test/yogurt",
				Nutrients: []ProductNutrientInput{{NutrientCode: scenario.code, Unit: scenario.unit,
					BasisMilli: 100_000, BasisUnit: scenario.basisUnit, AmountMilli: scenario.amount, Range: scenario.bounds}},
			})
			if err != nil {
				t.Fatal(err)
			}
			date := fmt.Sprintf("2026-11-%02d", index+1)
			meal, err := store.Create(ctx, account, date, CreateMeal{
				Name: product.Name, Date: date, Grams: 100, CompositionVersionID: &version.ID,
			})
			if err != nil || meal.CompositionVersionID == nil || *meal.CompositionVersionID != version.ID {
				t.Fatalf("meal = %+v, error = %v", meal, err)
			}
			day, err := store.Summary(ctx, account, date)
			if err != nil || day.MealCount != 1 {
				t.Fatalf("day = %+v, error = %v", day, err)
			}
			if scenario.wantKnown {
				if meal.ProteinMg == nil || *meal.ProteinMg != scenario.wantAmount ||
					day.KnownProtein == nil || *day.KnownProtein != int64(scenario.wantAmount) || day.ProteinCount != 1 {
					t.Fatalf("meal and day do not contain %d mg: %+v, %+v", scenario.wantAmount, meal, day)
				}
			} else if meal.ProteinMg != nil || day.KnownProtein != nil || day.ProteinCount != 0 {
				t.Fatalf("unknown protein was counted: %+v, %+v", meal, day)
			}
		})
	}
}

func TestProductCompositionVersionsAndRollback(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (version integer PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	legacyMigrations := []string{
		initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
	}
	for version, schema := range legacyMigrations {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations VALUES ($1)`, version+1); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	const (
		owner     = "composition-owner"
		other     = "other-composition-owner"
		oldSource = "https://manufacturer.example/crispbread/legacy#nutrition"
		sourceV1  = "https://manufacturer.example/crispbread/label"
		sourceV2  = "https://manufacturer.example/crispbread/label-revised"
	)
	for _, account := range []string{owner, other} {
		if err := store.EnsureAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
	product, err := store.CreateProduct(ctx, owner, "Тестовые хлебцы")
	if err != nil {
		t.Fatal(err)
	}
	var standaloneID string
	err = pool.QueryRow(ctx, `
		INSERT INTO food_product_nutrients (account_id, product_id, nutrient_code, amount_milli, unit, basis_milli, basis_unit, source_url)
		VALUES ($1, $2, 'fiber', 0, 'g', 100000, 'g', $3) RETURNING id::text`,
		owner, product.ID, oldSource,
	).Scan(&standaloneID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.ProductNutrient(ctx, owner, product.ID, standaloneID)
	if err != nil || legacy.SourceURL != oldSource || legacy.AmountMilli == nil || *legacy.AmountMilli != 0 {
		t.Fatalf("v6 observation = %+v, error %v", legacy, err)
	}

	protein := ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(12_000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	}
	fiber := ProductNutrientInput{
		NutrientCode: "fiber", Range: &ProductNutrientRange{MinMilli: 800, MaxMilli: 1_200},
		Unit: "g", BasisMilli: 100_000, BasisUnit: "g", SourceURL: sourceV1,
	}
	initial := ProductCompositionInput{SourceURL: sourceV1, Nutrients: []ProductNutrientInput{protein, fiber}}
	first, err := store.RecordProductComposition(ctx, owner, product.ID, initial)
	if err != nil {
		t.Fatal(err)
	}
	protein.AmountMilli = new(int64(13_000))
	fiber.SourceURL = ""
	second, err := store.RecordProductComposition(ctx, owner, product.ID, ProductCompositionInput{
		SourceURL: sourceV2, Nutrients: []ProductNutrientInput{protein, fiber},
	})
	if err != nil || first.ID == "" || second.ID == "" || first.ID == second.ID {
		t.Fatalf("distinct version IDs expected: %q %q, error %v", first.ID, second.ID, err)
	}
	reader := NewStore(pool)
	for _, version := range []struct {
		recorded ProductComposition
		source   string
		protein  int64
	}{{first, sourceV1, 12_000}, {second, sourceV2, 13_000}} {
		got, err := reader.ProductComposition(ctx, owner, product.ID, version.recorded.ID)
		if err != nil || !reflect.DeepEqual(got, version.recorded) || got.ProductID != product.ID ||
			got.SourceURL != version.source || got.RecordedAt.IsZero() || len(got.Nutrients) != 2 {
			t.Fatalf("read composition = %+v, want %+v, error %v", got, version.recorded, err)
		}
		wantFiber := fiber
		wantFiber.SourceURL = version.source
		wantProtein := protein
		wantProtein.AmountMilli = &version.protein
		wantProtein.SourceURL = version.source
		for index, want := range []ProductNutrientInput{wantFiber, wantProtein} {
			row := got.Nutrients[index]
			read, err := reader.ProductNutrient(ctx, owner, product.ID, row.ID)
			if err != nil || !reflect.DeepEqual(read, row) || !reflect.DeepEqual(row.ProductNutrientInput, want) {
				t.Fatalf("composition observation = %+v, want %+v, error %v", row, want, err)
			}
		}
	}
	if _, err := store.RecordProductComposition(ctx, other, product.ID, initial); !errors.Is(err, ErrProductNotFound) {
		t.Fatalf("foreign account wrote a composition: %v", err)
	}
	if _, err := store.ProductComposition(ctx, other, product.ID, first.ID); !errors.Is(err, ErrProductCompositionNotFound) {
		t.Fatalf("foreign account read a composition: %v", err)
	}
	for _, input := range []ProductCompositionInput{
		{SourceURL: sourceV1, Nutrients: []ProductNutrientInput{fiber, fiber}},
		{SourceURL: sourceV2, Nutrients: initial.Nutrients},
	} {
		if _, err := store.RecordProductComposition(ctx, owner, product.ID, input); !errors.Is(err, ErrInvalidProductComposition) {
			t.Fatalf("accepted inconsistent composition input: %v", err)
		}
	}

	// Force the second row to fail in SQL after the header and first row were inserted.
	if _, err := pool.Exec(ctx, `ALTER TABLE food_product_nutrients
		ADD CONSTRAINT test_reject_zinc CHECK (nutrient_code <> 'zinc')`); err != nil {
		t.Fatal(err)
	}
	zinc := ProductNutrientInput{
		NutrientCode: "zinc", AmountMilli: new(int64(1_000)), Unit: "mg", BasisMilli: 100_000, BasisUnit: "g",
	}
	_, err = store.RecordProductComposition(ctx, owner, product.ID, ProductCompositionInput{
		SourceURL: sourceV2, Nutrients: []ProductNutrientInput{fiber, zinc},
	})
	var violation *pgconn.PgError
	if !errors.As(err, &violation) || violation.Code != "23514" || violation.ConstraintName != "test_reject_zinc" {
		t.Fatalf("expected PostgreSQL to reject the second observation, got %v", err)
	}
	var versionCount, groupedCount int
	err = pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM food_product_composition_versions WHERE account_id=$1 AND product_id=$2),
		(SELECT count(*) FROM food_product_nutrients WHERE account_id=$1 AND product_id=$2 AND composition_version_id IS NOT NULL)`,
		owner, product.ID,
	).Scan(&versionCount, &groupedCount)
	if err != nil || versionCount != 2 || groupedCount != 4 {
		t.Fatalf("failed write left %d versions and %d observations, error %v", versionCount, groupedCount, err)
	}
}
