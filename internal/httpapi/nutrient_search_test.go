package httpapi

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

func TestNutrientSearchHTTPFindsStoredEvidenceAfterPurchase(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	ctx := t.Context()
	identity := &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
		Brand: "Тестовый бренд", Name: "Йогурт", PackageQuantityMilli: 130_000, PackageUnit: "g",
	}}
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: "Йогурт", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/products/" + product.ID + "/nutrient-search"
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, path, "", ""))
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, path, "", ""))
	expectStockError(t, request(handler, http.MethodGet, path, "", ""), http.StatusNotFound, "nutrient_search_not_found", "")
	expectStockError(t, request(handler, http.MethodPost, path, "", `{}`), http.StatusBadRequest, "invalid_request", "body")
	expectStockError(t, request(other, http.MethodPost, path, "", ""), http.StatusNotFound, "product_not_found", "")

	zero := int64(0)
	composition, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/confirmed",
		Nutrients: []nutrition.ProductNutrientInput{
			{NutrientCode: "fiber", Unit: "g", AmountMilli: &zero, BasisUnit: "g", BasisMilli: 100_000},
			{NutrientCode: "iron", Unit: "mg", Range: &nutrition.ProductNutrientRange{MinMilli: 400, MaxMilli: 800}, BasisUnit: "g", BasisMilli: 100_000},
			{NutrientCode: "sodium", Unit: "mg", BasisUnit: "g", BasisMilli: 100_000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reading, err := store.RecordPackageReading(ctx, owner, "test-package", product.ID, nutrition.PackageReadingInput{
		Identity: *identity, PackageRevision: "test-pack-v2",
		Panels: []packagelabel.Panel{{Side: "front", SourceURL: "https://example.test/pack", Text: "Йод 25 мкг на 100 г"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "101", FD: "102", FP: "103"},
		PurchasedAt:    time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond),
		Items:          []nutrition.ReceiptItem{{Name: product.Name, QuantityMilli: 1_000, QuantityUnit: "piece", Identity: identity}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", string(receipt)), http.StatusCreated)
	queued := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	prioritized := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK)
	if queued.ID == "" || queued.Status != "queued" || queued.Priority || prioritized.ID != queued.ID || !prioritized.Priority {
		t.Fatalf("initial and prioritized search: %+v, %+v", queued, prioritized)
	}
	if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || !processed {
		t.Fatalf("process search: %v, %v", processed, err)
	}
	got := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if got.ID != queued.ID || got.Status != "found" || got.ProductID != product.ID || got.CompositionVersionID == nil ||
		*got.CompositionVersionID != composition.ID || got.PackageReadingID == nil || *got.PackageReadingID != reading.ID {
		t.Fatalf("completed search: %+v", got)
	}
	if replay := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK); !reflect.DeepEqual(replay, got) {
		t.Fatalf("manual action changed completed result: %+v, want %+v", replay, got)
	}
	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "nutrient_search_not_found", "")

	versionPath := "/v1/products/" + product.ID + "/composition-versions/" + composition.ID
	version := decode[productCompositionResponse](t, request(handler, http.MethodGet, versionPath, "", ""), http.StatusOK)
	if version.ID != composition.ID || version.SourceURL != composition.SourceURL || len(version.Nutrients) != 3 {
		t.Fatalf("unexpected composition: %+v", version)
	}
	fiber, iron, sodium := version.Nutrients[0], version.Nutrients[1], version.Nutrients[2]
	if fiber.Code != "fiber" || fiber.AmountMilli == nil || *fiber.AmountMilli != 0 || iron.Code != "iron" ||
		iron.RangeMilli == nil || *iron.RangeMilli != (nutrition.AmountRange{Min: 400, Max: 800}) ||
		sodium.Code != "sodium" || sodium.AmountMilli != nil || sodium.RangeMilli != nil {
		t.Fatalf("inconsistent composition quantities: %+v", version.Nutrients)
	}
	expectStockError(t, request(other, http.MethodGet, versionPath, "", ""), http.StatusNotFound, "composition_version_not_found", "")
	bare, err := store.CreateProduct(ctx, owner, "Йогурт без фасовки")
	if err != nil {
		t.Fatal(err)
	}
	expectStockError(t, request(handler, http.MethodPost, "/v1/products/"+bare.ID+"/nutrient-search", "", ""), http.StatusConflict, "product_identity_required", "")
}
