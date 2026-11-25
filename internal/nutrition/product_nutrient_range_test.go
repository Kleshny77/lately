package nutrition

import (
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestProductNutrientRangeAndUpgrade(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (version integer PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	legacyMigrations := []string{initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema}
	for version, schema := range legacyMigrations {
		if _, err := pool.Exec(ctx, schema); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations VALUES ($1)`, version+1); err != nil {
			t.Fatal(err)
		}
	}
	store := NewStore(pool)
	const account = "range-owner"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	product, err := store.CreateProduct(ctx, account, "Хлебцы для проверки диапазона")
	if err != nil {
		t.Fatal(err)
	}
	base := ProductNutrientInput{
		NutrientCode: "fiber", Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
		SourceURL: "https://manufacturer.example/crispbread#nutrition",
	}
	legacyAmounts := []*int64{new(int64(125)), new(int64(0)), nil}
	var legacyIDs []string
	for _, amount := range legacyAmounts {
		// Seed a real v5 row before min_milli and max_milli exist.
		var id string
		err := pool.QueryRow(ctx, `
			INSERT INTO food_product_nutrients (account_id, product_id, nutrient_code, amount_milli, unit, basis_milli, basis_unit, source_url)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id::text`,
			account, product.ID, base.NutrientCode, amount, base.Unit, base.BasisMilli, base.BasisUnit, base.SourceURL,
		).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		legacyIDs = append(legacyIDs, id)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for index, id := range legacyIDs {
		want := base
		want.AmountMilli = legacyAmounts[index]
		got, err := store.ProductNutrient(ctx, account, product.ID, id)
		if err != nil || !reflect.DeepEqual(got.ProductNutrientInput, want) {
			t.Fatalf("upgraded observation %s has input %+v and error %v, want %+v", id, got.ProductNutrientInput, err, want)
		}
	}

	for _, interval := range []ProductNutrientRange{{MinMilli: 800, MaxMilli: 1_200}, {MaxMilli: 500}} {
		input := base
		input.Range = &interval
		written, err := store.RecordProductNutrient(ctx, account, product.ID, input)
		if err != nil {
			t.Fatal(err)
		}
		observed, err := NewStore(pool).ProductNutrient(ctx, account, product.ID, written.ID)
		if err != nil || !reflect.DeepEqual(observed.ProductNutrientInput, input) {
			t.Fatalf("read range %+v, want input %+v, error %v", observed, input, err)
		}
	}

	for _, invalid := range []ProductNutrientRange{{MinMilli: -1, MaxMilli: 500}, {MinMilli: 500, MaxMilli: 100}} {
		input := base
		input.Range = &invalid
		if _, err := store.RecordProductNutrient(ctx, account, product.ID, input); !errors.Is(err, ErrInvalidProductNutrient) {
			t.Fatalf("accepted invalid range %+v, error %v", invalid, err)
		}
	}
	conflicting := base
	conflicting.AmountMilli = new(int64(0))
	conflicting.Range = &ProductNutrientRange{MinMilli: 800, MaxMilli: 1_200}
	if _, err := store.RecordProductNutrient(ctx, account, product.ID, conflicting); !errors.Is(err, ErrInvalidProductNutrient) {
		t.Fatalf("accepted point value with range, error %v", err)
	}

	for _, bounds := range [][2]*int64{{new(int64(0)), nil}, {nil, new(int64(500))}} {
		_, err := pool.Exec(ctx, `UPDATE food_product_nutrients SET min_milli=$1, max_milli=$2
			WHERE account_id=$3 AND product_id=$4 AND id=$5`,
			bounds[0], bounds[1], account, product.ID, legacyIDs[2])
		var violation *pgconn.PgError
		if !errors.As(err, &violation) || violation.Code != "23514" || violation.ConstraintName != "food_product_nutrient_amount" {
			t.Fatalf("PostgreSQL did not reject half a range: %v", err)
		}
	}
}
