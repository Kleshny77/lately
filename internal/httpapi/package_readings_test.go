package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

func TestPackageReadingHTTPRoutes(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	product, err := store.CreateProductCard(t.Context(), owner, nutrition.CreateProduct{
		Name: "Тестовый йогурт",
		Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
			Brand: "Тестовый бренд", Name: "Йогурт", PackageQuantityMilli: 200_000, PackageUnit: "g",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	protein := int64(12_000)
	version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/composition",
		Nutrients: []nutrition.ProductNutrientInput{{
			NutrientCode: "protein", Unit: "g", AmountMilli: &protein, BasisMilli: 100_000, BasisUnit: "g",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/products/" + product.ID + "/package-readings"
	body := fmt.Sprintf(`{
		"package_revision":"pack-a",
		"identity":{"variant":{"brand":"Тестовый бренд","name":"Йогурт","package_quantity_milli":200000,"package_unit":"g"}},
		"composition_version_id":%q,
		"panels":[{"side":"front","source_url":"https://example.test/front","text":"Йод 25 мкг на 100 г"},
			{"side":"back","source_url":"https://example.test/back","text":"На 100 г\nБелок 8,2 г"}]
	}`, strings.ToUpper(version.ID))

	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, path, "test-label", body))
	expectStockError(t, request(handler, http.MethodPost, path, "", body), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	expectStockError(t, request(handler, http.MethodPost, path, "oversized", strings.Repeat(" ", maxPackageReadingJSONBytes)+body),
		http.StatusBadRequest, "invalid_request", "body")
	expectStockError(t, request(handler, http.MethodPost, path, "bad-version", strings.Replace(body, strings.ToUpper(version.ID), "invalid", 1)),
		http.StatusBadRequest, "invalid_request", "composition_version_id")
	expectStockError(t, request(other, http.MethodPost, path, "test-label", body), http.StatusNotFound, "product_not_found", "")
	expectStockError(t, request(handler, http.MethodPost, path, "test-label", strings.Replace(body, "200000", "250000", 1)),
		http.StatusConflict, "package_identity_mismatch", "")

	created := request(handler, http.MethodPost, path, "test-label", body)
	reading := decode[nutrition.PackageReading](t, created, http.StatusCreated)
	location := path + "/" + reading.ID
	if reading.ID == "" || reading.ProductID != product.ID || reading.PackageRevision != "pack-a" || reading.RecordedAt.IsZero() ||
		reading.CompositionVersionID == nil || *reading.CompositionVersionID != version.ID || created.Header().Get("Location") != location {
		t.Fatalf("unexpected reading: %s, headers: %v", created.Body, created.Header())
	}
	if len(reading.Claims) != 2 || reading.Claims[0].NutrientCode != "iodine" || reading.Claims[0].Status != "extracted" ||
		reading.Claims[0].PanelIndex != 1 || reading.Claims[0].Quote != "Йод 25 мкг на 100 г" || reading.Claims[0].Unit != "ug" ||
		reading.Claims[1].NutrientCode != "protein" || reading.Claims[1].PanelIndex != 2 || reading.Claims[1].LineNumber != 2 ||
		reading.Claims[1].AmountMilli == nil || *reading.Claims[1].AmountMilli != 8_200 {
		t.Fatalf("unexpected claims: %s", created.Body)
	}
	replay := request(handler, http.MethodPost, path, "test-label", body)
	if replayReading := decode[nutrition.PackageReading](t, replay, http.StatusCreated); !reflect.DeepEqual(replayReading, reading) || replay.Header().Get("Location") != location {
		t.Fatalf("replay: %s, headers: %v", replay.Body, replay.Header())
	}
	expectStockError(t, request(handler, http.MethodPost, path, "test-label", strings.Replace(body, "pack-a", "pack-b", 1)),
		http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(other, http.MethodGet, location, "", ""), http.StatusNotFound, "package_reading_not_found", "")
	expectStockError(t, request(handler, http.MethodGet, path+"/malformed", "", ""), http.StatusNotFound, "package_reading_not_found", "")
	if got := decode[nutrition.PackageReading](t, request(handler, http.MethodGet, location, "", ""), http.StatusOK); !reflect.DeepEqual(got, reading) {
		t.Fatalf("readback: %+v, want %+v", got, reading)
	}
	if got, err := store.ProductComposition(t.Context(), owner, product.ID, version.ID); err != nil || !reflect.DeepEqual(got, version) {
		t.Fatalf("stored composition changed: %+v, %v", got, err)
	}
}
