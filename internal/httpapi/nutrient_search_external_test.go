package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

type catalogNutrientFixture struct {
	identity nutrition.ProductIdentity
}

func (*catalogNutrientFixture) Name() string { return "open_food_facts" }

func (*catalogNutrientFixture) SupportedNutrients() []string { return []string{"fiber"} }

func (fixture *catalogNutrientFixture) Lookup(_ context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	fixture.identity = identity
	return nutrition.ExternalNutrientResult{
		Source: fixture.Name(), Status: "found", SourceURL: "https://world.openfoodfacts.org/product/4006381333931",
		Nutrients: []nutrition.ExternalNutrientCandidate{{
			NutrientCode: "fiber", Unit: "g", AmountMilli: 0, BasisUnit: "g", BasisMilli: 100_000,
		}},
	}, nil
}

func TestReceiptExternalNutrientCandidatesAreScopedAndSeparate(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	ctx := t.Context()
	identity := &nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &nutrition.ProductVariant{
		Brand: "Тестовый бренд", Name: "Йогурт натуральный", PackageQuantityMilli: 130_000, PackageUnit: "g",
	}}
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: identity.Variant.Name, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "301", FD: "302", FP: "303"},
		PurchasedAt:    time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond),
		Items:          []nutrition.ReceiptItem{{Name: product.Name, QuantityMilli: 1_000, QuantityUnit: "piece", Identity: identity}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", string(receipt)), http.StatusCreated)
	path := "/v1/products/" + product.ID + "/nutrient-search"
	queued := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if queued.ID == "" || queued.Status != "queued" || queued.ExternalResult != nil {
		t.Fatalf("unexpected queued search: %+v", queued)
	}
	fixture := &catalogNutrientFixture{}
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, fixture); err != nil || !processed {
		t.Fatalf("external processing: %t, %v", processed, err)
	}
	got := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if got.ID != queued.ID || got.Status != "found" || got.PackageReadingID != nil || got.CompositionVersionID != nil ||
		got.ExternalResult == nil || got.ExternalResult.Source != "open_food_facts" || got.ExternalResult.Status != "found" ||
		got.ExternalResult.SourceURL != "https://world.openfoodfacts.org/product/4006381333931" ||
		!reflect.DeepEqual(fixture.identity, *product.Identity) {
		t.Fatalf("unexpected external search: %+v, identity: %+v", got, fixture.identity)
	}
	want := []nutrition.ExternalNutrientCandidate{{NutrientCode: "fiber", Unit: "g", AmountMilli: 0, BasisUnit: "g", BasisMilli: 100_000}}
	if !reflect.DeepEqual(got.ExternalResult.Nutrients, want) {
		t.Fatalf("external values: %+v, want %+v", got.ExternalResult.Nutrients, want)
	}
	var versions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM food_product_composition_versions WHERE account_id=$1 AND product_id=$2`,
		owner, product.ID).Scan(&versions); err != nil || versions != 0 {
		t.Fatalf("confirmed versions = %d, err = %v", versions, err)
	}
	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "nutrient_search_not_found", "")
}
