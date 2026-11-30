package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestRecipeInventoryExpiryThroughREST(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	ctx := t.Context()
	handler := NewHandler(store, testSessions{account: owner})
	const name = "Тестовый йогурт Север"
	product, err := store.CreateProduct(ctx, owner, name)
	if err != nil {
		t.Fatal(err)
	}
	receive := func(key string, purchasedAt time.Time, quantity int64) nutrition.StockLot {
		t.Helper()
		lot, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: purchasedAt, QuantityMilli: quantity, QuantityUnit: "piece",
		})
		if err != nil || !created {
			t.Fatalf("lot fixture: %+v, %v", lot, err)
		}
		return lot
	}
	changeExpiry := func(lot nutrition.StockLot, next string, expected string) {
		t.Helper()
		body := fmt.Sprintf(`{"expires_on":%q,"expected_expires_on":%s}`, next, expected)
		path := lotsPath + "/" + lot.ID + "/expiry"
		response := decode[nutrition.StockLot](t, request(handler, http.MethodPut, path, "", body), http.StatusOK)
		if response.ExpiresOn == nil || *response.ExpiresOn != next ||
			response.RemainingQuantityMilli != lot.RemainingQuantityMilli || !response.ReceivedAt.Equal(lot.ReceivedAt) {
			t.Fatalf("expiry update changed physical stock: %+v", response)
		}
	}
	oldPurchase := time.Now().Add(-time.Hour)
	expired := receive("expired-lot", oldPurchase, 2000)
	receive("undated-lot", oldPurchase, 1000)
	changeExpiry(expired, "2000-02-29", "null")
	path := currentInventoryPath(name, "piece")
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""),
		"calculated", new(int64(3000)), new(int64(3000)), new(int64(1000)), nil)

	count := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(name, 3000, "piece", time.Now())), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""),
		"confirmed", new(int64(3000)), new(int64(3000)), nil, &count)
	receive("fresh-lot", time.Now(), 2000)
	expiredAfterCount := receive("expired-post-count-lot", time.Now(), 1000)
	changeExpiry(expiredAfterCount, "2000-02-29", "null")
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""),
		"calculated", new(int64(6000)), new(int64(6000)), new(int64(2000)), &count)

	changeExpiry(expired, "2099-12-31", `"2000-02-29"`)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""),
		"calculated", new(int64(6000)), new(int64(6000)), new(int64(5000)), &count)
}
