package httpapi

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestReceiptProductMatch(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	foreign := NewHandler(store, testSessions{account: "other-account"})
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	createProduct := func(h http.Handler, name string, identity *nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		response := request(h, http.MethodPost, "/v1/products", "", encode(nutrition.CreateProduct{Name: name, Identity: identity}))
		product := decode[nutrition.Product](t, response, http.StatusCreated)
		if response.Header().Get("Location") != "/v1/products/"+product.ID || product.ID == "" {
			t.Fatalf("unexpected product location: %v", response.Header())
		}
		return product
	}
	variant := nutrition.ProductVariant{Brand: "Заря", Name: "Йогурт натуральный", PackageQuantityMilli: 150_000, PackageUnit: "g"}
	identity := &nutrition.ProductIdentity{GTIN: "036000291452", Variant: &variant}
	yogurt := createProduct(handler, "Йогурт Заря", identity)
	if yogurt.Identity == nil || yogurt.Identity.GTIN != "00036000291452" || !reflect.DeepEqual(yogurt.Identity.Variant, &variant) {
		t.Fatalf("unexpected stored identity: %+v", yogurt)
	}
	path := "/v1/products/" + yogurt.ID
	read := decode[nutrition.Product](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(read, yogurt) {
		t.Fatalf("product changed after read: %+v", read)
	}
	expectStatus(t, requestWithToken(handler, "", http.MethodGet, path, "", ""), http.StatusUnauthorized)
	expectStatus(t, requestWithToken(handler, "", http.MethodPost, "/v1/products", "", `{"name":"Товар"}`), http.StatusUnauthorized)
	expectStatus(t, request(foreign, http.MethodGet, path, "", ""), http.StatusNotFound)
	duplicate := decode[apiError](t, request(handler, http.MethodPost, "/v1/products", "",
		`{"name":"Другая карточка","identity":{"gtin":"00036000291452"}}`), http.StatusConflict)
	if duplicate.Code != "product_gtin_conflict" {
		t.Fatalf("unexpected duplicate GTIN error: %+v", duplicate)
	}
	createProduct(foreign, "Та же марка и упаковка", identity)
	createProduct(foreign, "Чужой товар", &nutrition.ProductIdentity{GTIN: "96385074"})

	foldedVariant := variant
	foldedVariant.Brand = " ЗАРЯ "
	foldedVariant.Name = "йогурт НАТУРАЛЬНЫЙ"
	largeVariant := variant
	largeVariant.PackageQuantityMilli = 300_000
	ambiguous := variant
	ambiguous.Name = "Йогурт клубничный"
	createProduct(handler, "Клубника А", &nutrition.ProductIdentity{Variant: &ambiguous})
	createProduct(handler, "Клубника Б", &nutrition.ProductIdentity{Variant: &ambiguous})

	input := nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC),
	}
	for _, item := range []struct {
		name     string
		identity *nutrition.ProductIdentity
	}{
		{"По штрихкоду", &nutrition.ProductIdentity{GTIN: identity.GTIN}},
		{"По полному варианту", &nutrition.ProductIdentity{Variant: &foldedVariant}},
		{"Другая фасовка", &nutrition.ProductIdentity{Variant: &largeVariant}},
		{"Штрихкод с противоречием", &nutrition.ProductIdentity{GTIN: identity.GTIN, Variant: &largeVariant}},
		{"Незнакомый штрихкод с известным вариантом", &nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &variant}},
		{"Два совпадения", &nutrition.ProductIdentity{Variant: &ambiguous}},
		{"Чужой штрихкод", &nutrition.ProductIdentity{GTIN: "96385074"}},
		{"Йогурт Заря", nil},
	} {
		input.Items = append(input.Items, nutrition.ReceiptItem{Name: item.name, QuantityMilli: 2000, QuantityUnit: "piece", Identity: item.identity})
	}
	receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", encode(input)), http.StatusCreated)
	if len(receipt.Items) != len(input.Items) {
		t.Fatalf("unexpected number of receipt items: %d", len(receipt.Items))
	}
	for index, item := range receipt.Items {
		if item.Name != input.Items[index].Name || item.QuantityMilli != 2000 {
			t.Fatalf("position %d changed: %+v", index, item)
		}
		if index < 2 {
			if item.ProductID == nil || *item.ProductID != yogurt.ID {
				t.Fatalf("missing product link for %q: %v", item.Name, item.ProductID)
			}
		} else if item.ProductID != nil {
			t.Fatalf("unexpected product link for %q: %s", item.Name, *item.ProductID)
		}
	}
	if receipt.Items[1].Identity.Variant.Brand != "ЗАРЯ" || receipt.Items[1].Identity.Variant.PackageQuantityMilli != 150_000 {
		t.Fatalf("source identity not retained: %+v", receipt.Items[1].Identity.Variant)
	}
	path = "/v1/receipts/" + receipt.ID
	readReceipt := decode[nutrition.Receipt](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(readReceipt, receipt) {
		t.Fatalf("receipt changed after read: %+v", readReceipt)
	}
	createProduct(handler, "Добавлен после чека", &nutrition.ProductIdentity{Variant: &largeVariant})
	input.Items[0].Identity.GTIN = "00036000291452"
	replay := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", encode(input)), http.StatusOK)
	if !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("retry changed stored receipt: %+v", replay)
	}
	input.Items[3].Identity.Variant = &variant
	conflict := decode[apiError](t, request(handler, http.MethodPost, "/v1/receipts", "", encode(input)), http.StatusConflict)
	if conflict.Code != "receipt_payload_conflict" || conflict.ReceiptID != receipt.ID {
		t.Fatalf("unexpected changed receipt response: %+v", conflict)
	}
	for _, invalidIdentity := range []string{`{}`, `{"gtin":"036000291453"}`, `{"variant":{"brand":"Заря","name":"Йогурт"}}`} {
		body := `{"name":"Товар","identity":` + invalidIdentity + `}`
		invalid := decode[apiError](t, request(handler, http.MethodPost, "/v1/products", "", body), http.StatusBadRequest)
		if invalid.Field != "identity" {
			t.Fatalf("unexpected identity validation: %+v", invalid)
		}
	}
	injected := strings.Replace(receiptJSON, `"quantity_unit": "piece"`, `"quantity_unit": "piece", "product_id": "`+yogurt.ID+`"`, 1)
	expectStatus(t, request(handler, http.MethodPost, "/v1/receipts", "", injected), http.StatusBadRequest)
}
