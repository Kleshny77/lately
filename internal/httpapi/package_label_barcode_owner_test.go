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

func TestPackageReadingRejectsBarcodeOwnedByAnotherCard(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	ctx := t.Context()
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	const shortGTIN, canonicalGTIN, foreignGTIN = "036000291452", "00036000291452", "4006381333931"
	const name = "Тестовый натуральный йогурт"
	smallVariant := nutrition.ProductVariant{Brand: "Заря", Name: name, PackageQuantityMilli: 150_000, PackageUnit: "g"}
	largeVariant := smallVariant
	largeVariant.PackageQuantityMilli = 300_000
	createCard := func(h http.Handler, gtin string, variant *nutrition.ProductVariant) nutrition.Product {
		t.Helper()
		body := encode(nutrition.CreateProduct{Name: name, Identity: &nutrition.ProductIdentity{GTIN: gtin, Variant: variant}})
		return decode[nutrition.Product](t, request(h, http.MethodPost, "/v1/products", "", body), http.StatusCreated)
	}
	labelBody := func(gtin string, variant *nutrition.ProductVariant) string {
		return encode(nutrition.PackageReadingInput{
			PackageRevision: "synthetic-label",
			Identity:        nutrition.ProductIdentity{GTIN: gtin, Variant: variant},
			Panels: []packagelabel.Panel{{
				Side: "front", SourceURL: "https://example.test/label", Text: "Йод 25 мкг на 100 г",
			}},
		})
	}
	readLabel := func(productID, operation, gtin string, variant *nutrition.ProductVariant) *nutrition.PackageReading {
		t.Helper()
		response := request(handler, http.MethodPost, "/v1/products/"+productID+"/package-readings", operation, labelBody(gtin, variant))
		reading := decode[nutrition.PackageReading](t, response, http.StatusCreated)
		if reading.ID == "" || reading.ProductID != productID ||
			response.Header().Get("Location") != "/v1/products/"+productID+"/package-readings/"+reading.ID {
			t.Fatalf("unexpected saved label: %+v", reading)
		}
		return &reading
	}

	small := createCard(handler, "", &smallVariant)
	labelPath := "/v1/products/" + small.ID + "/package-readings"
	previous := readLabel(small.ID, "previously-accepted-label", shortGTIN, &smallVariant)
	if previous.Identity.GTIN != canonicalGTIN {
		t.Fatalf("previous label did not store canonical GTIN: %+v", previous.Identity)
	}
	large := createCard(handler, shortGTIN, &largeVariant)
	searchPath := "/v1/products/" + small.ID + "/nutrient-search"
	expectStatus(t, request(handler, http.MethodPost, searchPath, "", ""), http.StatusOK)
	if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || !processed {
		t.Fatalf("saved label did not reach local search: processed=%v error=%v", processed, err)
	}
	before := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusOK)
	if before.Status != "found" || before.PackageReadingID == nil || *before.PackageReadingID != previous.ID {
		t.Fatalf("unexpected search source before rejecting a label: %+v", before)
	}

	if replay := readLabel(small.ID, "previously-accepted-label", canonicalGTIN, &smallVariant); !reflect.DeepEqual(replay, previous) {
		t.Fatalf("adding the barcode owner changed a previously accepted replay: before=%+v after=%+v", previous, replay)
	}
	for _, conflict := range []struct{ operation, gtin string }{
		{"new-short-conflict", shortGTIN}, {"new-canonical-conflict", canonicalGTIN},
	} {
		expectStockError(t, request(handler, http.MethodPost, labelPath, conflict.operation, labelBody(conflict.gtin, &smallVariant)),
			http.StatusConflict, "package_identity_mismatch", "")
	}
	conflictingReceipt := encode(nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "7001", FD: "7002", FP: "7003"},
		PurchasedAt:    time.Now().UTC().Add(-time.Hour),
		Items: []nutrition.ReceiptItem{{
			Name: name, QuantityMilli: 1000, QuantityUnit: "piece",
			Identity: &nutrition.ProductIdentity{GTIN: shortGTIN, Variant: &smallVariant},
		}},
	})
	receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", conflictingReceipt), http.StatusCreated)
	if len(receipt.Items) != 1 || receipt.Items[0].ProductID != nil {
		t.Fatalf("the same barcode and variant conflict was linked from a receipt: %+v", receipt.Items)
	}
	var versions, readings, jobs int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM food_product_composition_versions WHERE account_id=$1),
		(SELECT count(*) FROM product_package_readings WHERE account_id=$1),
		(SELECT count(*) FROM product_nutrient_searches WHERE account_id=$1)`,
		owner).Scan(&versions, &readings, &jobs); err != nil || versions != 0 || readings != 1 || jobs != 1 {
		t.Fatalf("conflict or replay mutated state: versions=%d readings=%d jobs=%d error=%v", versions, readings, jobs, err)
	}
	if after := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusOK); !reflect.DeepEqual(after, before) {
		t.Fatalf("prior search source changed: before=%+v after=%+v", before, after)
	}

	readLabel(large.ID, "label-for-actual-owner", shortGTIN, &largeVariant)
	readLabel(small.ID, "variant-only-label", "", &smallVariant)
	createCard(other, foreignGTIN, &largeVariant)
	readLabel(small.ID, "label-with-foreign-account-barcode", foreignGTIN, &smallVariant)
}
