package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestReceiptVarietiesSurviveUnassignedPhysicalCount(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	encode := func(value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	names := []string{"Яблоки Антоновка", "Яблоки Гала", "Яблоки Гренни Смит"}
	var items []nutrition.ReceiptItem
	for _, name := range names {
		identity := &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
			Brand: "Тестовый сад", Name: name, PackageQuantityMilli: 500000, PackageUnit: "g",
		}}
		decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
			encode(nutrition.CreateProduct{Name: name, Identity: identity})), http.StatusCreated)
		items = append(items, nutrition.ReceiptItem{Name: name, Identity: identity, QuantityMilli: 2000, QuantityUnit: "piece"})
	}
	purchasedAt := time.Now().Add(-48 * time.Hour)
	body := encode(nutrition.CreateReceipt{FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "11", FD: "22", FP: "33"},
		PurchasedAt: purchasedAt, Items: items})
	receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusCreated)
	for index := range names {
		decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "",
			stockReceiptBody(receipt.ID, index+1)), http.StatusCreated)
	}
	count := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("Яблоки", 4000, "piece", time.Now())), http.StatusCreated)
	for _, query := range append([]string{"яблоки"}, names...) {
		resolution, err := store.ResolveCurrentStock(t.Context(), owner, query)
		if err != nil || len(resolution.Candidates) != 0 || len(resolution.CountObservations) != 1 ||
			resolution.CountObservations[0].CountID != count.ID || !resolution.HasPurchaseHistory {
			t.Fatalf("group count must remain unassigned for %q: %+v, %v", query, resolution, err)
		}
	}
	for index, name := range names {
		if receipt.Items[index].Name != name || receipt.Items[index].ProductID == nil {
			t.Fatalf("source variant lost: %+v", receipt.Items[index])
		}
		current := decode[nutrition.CurrentInventory](t, request(handler, http.MethodGet,
			currentInventoryPath(name, "piece"), "", ""), http.StatusOK)
		if current.RecipeAvailableMilli != nil && *current.RecipeAvailableMilli > 0 ||
			current.MinQuantityMilli != nil && *current.MinQuantityMilli > 0 {
			t.Fatalf("group count reintroduced the old quantity for %q: %+v", name, current)
		}
		path := purchasedProductsPath + "?q=" + url.QueryEscape(name)
		result := decode[nutrition.PurchasedProductResolution](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
		if result.Status != "matched" || result.ProductID != *receipt.Items[index].ProductID {
			t.Fatalf("source variant no longer searchable for %q: %+v", name, result)
		}
	}
	replayed := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusOK)
	if !reflect.DeepEqual(replayed, receipt) {
		t.Fatalf("receipt replay changed source lines: %+v", replayed)
	}
}
