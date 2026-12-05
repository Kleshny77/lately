package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

type officialNutritionLabel struct {
	calls []nutrition.ProductIdentity
}

func (*officialNutritionLabel) Name() string { return "usda_food_data_central" }

func (*officialNutritionLabel) ProvidesOfficialLabel() bool { return true }

func (*officialNutritionLabel) SupportedNutrients() []string { return []string{"energy", "fat"} }

func (label *officialNutritionLabel) Lookup(_ context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	label.calls = append(label.calls, identity)
	return nutrition.ExternalNutrientResult{
		Status: "found", SourceURL: "https://example.test/official-130g", OfficialLabel: true,
		Nutrients: []nutrition.ExternalNutrientCandidate{
			{NutrientCode: "energy", AmountMilli: 50_000, Unit: "kcal", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: 0, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	}, nil
}

func TestNutrientAutoConfirmationKeepsOriginsInCompositionResponse(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	variant := nutrition.ProductVariant{Brand: "Тестовая марка", Name: "Йогурт", PackageUnit: "g", PackageQuantityMilli: 130_000}
	identity := nutrition.ProductIdentity{GTIN: "036000291452", Variant: &variant}
	card := nutrition.CreateProduct{Name: variant.Name, Identity: &identity}
	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "", encode(card)), http.StatusCreated)
	const oldSource = "https://example.test/old-130g"
	const packageSource = "https://example.test/package-130g"
	path := "/v1/products/" + product.ID
	versionPath := path + "/composition-versions"
	previous := decode[productCompositionResponse](t, request(handler, http.MethodPost, versionPath, "old-protein", `{
		"source_url":"https://example.test/old-130g","nutrients":[
			{"nutrient_code":"protein","amount_milli":8000,"unit":"g","basis_milli":100000,"basis_unit":"g"},
			{"nutrient_code":"carbohydrate","unit":"g","basis_milli":100000,"basis_unit":"g"}
		]}`), http.StatusCreated)

	label := encode(nutrition.PackageReadingInput{
		Identity: identity, PackageRevision: "test-130g",
		Panels: []packagelabel.Panel{{Side: "back", SourceURL: packageSource, Text: "На 130 г\nЭнергетическая ценность 65 ккал"}},
	})
	decode[nutrition.PackageReading](t, request(handler, http.MethodPost, path+"/package-readings", "label-130g", label), http.StatusCreated)
	buy := encode(nutrition.CreateManualStockLot{
		Product: &card, PurchasedAt: time.Now().UTC().Add(-time.Hour), QuantityMilli: 2000, QuantityUnit: "piece",
	})
	const purchasePath = "/v1/inventory/lots/manual"
	const operation = "buy-two-yogurts"
	arrival := decode[nutrition.StockLot](t, request(handler, http.MethodPost, purchasePath, operation, buy), http.StatusCreated)
	before := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path+"/nutrient-search", "", ""), http.StatusOK)
	catalog := &officialNutritionLabel{}
	if processed, err := store.ProcessNextExternalNutrientSearch(t.Context(), catalog); err != nil || !processed {
		t.Fatalf("process bought package: processed=%v error=%v", processed, err)
	}
	if len(catalog.calls) != 1 || catalog.calls[0].Variant == nil || *catalog.calls[0].Variant != variant {
		t.Fatalf("lookup did not use one 130 g package: %+v", catalog.calls)
	}
	resolved := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path+"/nutrient-search", "", ""), http.StatusOK)
	if resolved.ID != before.ID || resolved.CompositionVersionID == nil || *resolved.CompositionVersionID == previous.ID {
		t.Fatalf("search did not link the supplemented composition: %+v", resolved)
	}
	confirmedPath := versionPath + "/" + *resolved.CompositionVersionID
	confirmed := decode[productCompositionResponse](t, request(handler, http.MethodGet, confirmedPath, "", ""), http.StatusOK)
	expected := map[string]struct {
		amount *int64
		source string
	}{
		"carbohydrate": {nil, oldSource},
		"energy":       {new(int64(50_000)), packageSource},
		"fat":          {new(int64(0)), "https://example.test/official-130g"},
		"protein":      {new(int64(8_000)), oldSource},
	}
	for _, nutrient := range confirmed.Nutrients {
		want, exists := expected[nutrient.Code]
		source := nutrient.SourceURL
		if source == "" {
			source = confirmed.SourceURL
		}
		if !exists || !reflect.DeepEqual(nutrient.AmountMilli, want.amount) || nutrient.RangeMilli != nil ||
			source != want.source || nutrient.BasisMilli != 100_000 || nutrient.BasisUnit != "g" {
			t.Fatalf("unexpected composition nutrient: %+v source=%q", nutrient, source)
		}
		delete(expected, nutrient.Code)
	}
	if len(expected) != 0 {
		t.Fatalf("missing nutrients from the combined composition: %v", expected)
	}
	if historical := decode[productCompositionResponse](t, request(handler, http.MethodGet, versionPath+"/"+previous.ID, "", ""), http.StatusOK); !reflect.DeepEqual(historical, previous) {
		t.Fatalf("the old composition changed: %+v", historical)
	}
	expectStockError(t, request(other, http.MethodGet, confirmedPath, "", ""), http.StatusNotFound, "composition_version_not_found", "")
	if repeated := decode[nutrition.StockLot](t, request(handler, http.MethodPost, purchasePath, operation, buy), http.StatusOK); !reflect.DeepEqual(repeated, arrival) {
		t.Fatalf("purchase replay changed the lot: %+v", repeated)
	}
	if processed, err := nutrition.NewStore(pool).ProcessNextExternalNutrientSearch(t.Context(), catalog); err != nil || processed || len(catalog.calls) != 1 {
		t.Fatalf("restart repeated the completed search: processed=%v calls=%d error=%v", processed, len(catalog.calls), err)
	}
}
