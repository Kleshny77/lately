package nutrition

import (
	"errors"
	"reflect"
	"testing"
)

func TestProductNutrientPreservesSourceAndUnknown(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	store := NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const (
		owner = "product-owner"
		other = "other-product-owner"
	)
	for _, account := range []string{owner, other} {
		if err := store.EnsureAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
	product, err := store.CreateProduct(ctx, owner, "Ржаные хлебцы")
	if err != nil || product.ID == "" || product.Name != "Ржаные хлебцы" {
		t.Fatalf("create product = %+v, error %v", product, err)
	}
	foreign, err := store.CreateProduct(ctx, other, "Чужой продукт")
	if err != nil {
		t.Fatal(err)
	}

	base := ProductNutrientInput{
		NutrientCode: "fiber", Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
		SourceURL: "https://manufacturer.example/crispbread#nutrition",
	}
	fractional, zero := base, base
	fractional.AmountMilli = new(int64(125))
	zero.AmountMilli = new(int64(0))
	zero.SourceURL = "https://manufacturer.example/crispbread/new-label"
	var records []ProductNutrient
	for _, input := range []ProductNutrientInput{fractional, zero, base} {
		record, err := store.RecordProductNutrient(ctx, owner, product.ID, input)
		if err != nil {
			t.Fatal(err)
		}
		if record.ID == "" || record.ProductID != product.ID || record.RecordedAt.IsZero() ||
			!reflect.DeepEqual(record.ProductNutrientInput, input) {
			t.Fatalf("saved nutrient = %+v, want input %+v", record, input)
		}
		for _, previous := range records {
			if record.ID == previous.ID {
				t.Fatalf("record %s overwrote a previous observation", record.ID)
			}
		}
		records = append(records, record)
	}

	reader := NewStore(pool)
	for _, record := range records {
		got, err := reader.ProductNutrient(ctx, owner, product.ID, record.ID)
		if err != nil || !reflect.DeepEqual(got, record) {
			t.Fatalf("read %s = %+v, want %+v, error %v", record.ID, got, record, err)
		}
	}
	if _, err := store.RecordProductNutrient(ctx, other, product.ID, base); !errors.Is(err, ErrProductNotFound) {
		t.Fatalf("foreign product accepted an observation: %v", err)
	}
	if _, err := reader.ProductNutrient(ctx, other, product.ID, records[0].ID); !errors.Is(err, ErrProductNutrientNotFound) {
		t.Fatalf("foreign account could read an observation: %v", err)
	}
	if _, err := reader.ProductNutrient(ctx, owner, foreign.ID, records[0].ID); !errors.Is(err, ErrProductNutrientNotFound) {
		t.Fatalf("observation was readable through the wrong product ID: %v", err)
	}

	negative, wrongScheme := base, base
	negative.AmountMilli = new(int64(-1))
	wrongScheme.SourceURL = "ftp://manufacturer.example/label"
	for _, input := range []ProductNutrientInput{negative, wrongScheme} {
		if _, err := store.RecordProductNutrient(ctx, owner, product.ID, input); !errors.Is(err, ErrInvalidProductNutrient) {
			t.Fatalf("accepted invalid nutrient input %+v, error %v", input, err)
		}
	}
}
