package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

func TestReceiptPurchaseKeepsExactPackagesAndFoodHistory(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "existing-purchase-test-meal", create), http.StatusCreated)
	revisionsPath := "/v1/meals/" + meal.ID + "/revisions"
	readSnapshot := func() nutrition.SyncSnapshot {
		return decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)
	}
	before := readSnapshot()
	beforeDay := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
	beforeRevisions := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, revisionsPath, "", ""), http.StatusOK)
	if before.Cursor != 1 || beforeDay.MealCount != 1 || !reflect.DeepEqual(before.Meals, []nutrition.Meal{meal}) ||
		!reflect.DeepEqual(beforeRevisions, []nutrition.Meal{meal}) {
		t.Fatalf("unexpected initial meal state: snapshot=%+v day=%+v revisions=%+v", before, beforeDay, beforeRevisions)
	}

	const name = "Тестовый натуральный йогурт"
	smallVariant := nutrition.ProductVariant{Brand: "Заря", Name: name, PackageQuantityMilli: 150_000, PackageUnit: "g"}
	largeVariant := smallVariant
	largeVariant.PackageQuantityMilli = 300_000
	createCard := func(identity nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		body := encode(nutrition.CreateProduct{Name: name, Identity: &identity})
		return decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "", body), http.StatusCreated)
	}
	small := createCard(nutrition.ProductIdentity{GTIN: "036000291452", Variant: &smallVariant})
	large := createCard(nutrition.ProductIdentity{Variant: &largeVariant})
	if small.ID == "" || large.ID == "" || small.ID == large.ID || small.Identity == nil || large.Identity == nil ||
		!reflect.DeepEqual(small.Identity.Variant, &smallVariant) || !reflect.DeepEqual(large.Identity.Variant, &largeVariant) {
		t.Fatalf("the packages did not get separate cards: small=%+v large=%+v", small, large)
	}
	labelBody := encode(nutrition.PackageReadingInput{
		PackageRevision: "synthetic-300g",
		Identity:        nutrition.ProductIdentity{Variant: &largeVariant},
		Panels: []packagelabel.Panel{{
			Side: "back", SourceURL: "https://example.test/label-300g", Text: "На 100 г\nБелок 8,2 г",
		}},
	})
	labelPath := "/v1/products/" + large.ID + "/package-readings"
	label := decode[nutrition.PackageReading](t, request(handler, http.MethodPost, labelPath, "capture-300g-label", labelBody), http.StatusCreated)
	if label.ProductID != large.ID || !reflect.DeepEqual(label.Identity.Variant, &largeVariant) ||
		len(label.Claims) != 1 || label.Claims[0].NutrientCode != "protein" || label.Claims[0].Status != "extracted" ||
		label.Claims[0].AmountMilli == nil || *label.Claims[0].AmountMilli != 8200 {
		t.Fatalf("structured text did not retain the 300 g package evidence: %+v", label)
	}

	purchaseDay, err := time.Parse(time.DateOnly, meal.Date)
	if err != nil {
		t.Fatal(err)
	}
	input := nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "12345", FP: "98765"},
		PurchasedAt:    purchaseDay.Add(12 * time.Hour),
		StoreName:      "Тестовый магазин",
		Items: []nutrition.ReceiptItem{
			{Name: name, QuantityMilli: 2000, QuantityUnit: "piece", LineTotalKopecks: new(int64(17000)),
				Identity: &nutrition.ProductIdentity{GTIN: small.Identity.GTIN}},
			{Name: name, QuantityMilli: 3000, QuantityUnit: "piece", LineTotalKopecks: new(int64(29000)),
				Identity: &label.Identity},
			{Name: name, QuantityMilli: 1000, QuantityUnit: "piece", LineTotalKopecks: new(int64(9000)),
				Identity: &nutrition.ProductIdentity{GTIN: small.Identity.GTIN, Variant: &largeVariant}},
		},
	}
	receipts := make([]nutrition.Receipt, 0, 2)
	var bodies []string
	for _, fiscalNumber := range []string{"41", "42"} {
		input.FiscalIdentity.FD = fiscalNumber
		body := encode(input)
		response := request(handler, http.MethodPost, "/v1/receipts", "", body)
		receipt := decode[nutrition.Receipt](t, response, http.StatusCreated)
		if receipt.ID == "" || response.Header().Get("Location") != "/v1/receipts/"+receipt.ID ||
			receipt.FiscalIdentity != input.FiscalIdentity || !receipt.PurchasedAt.Equal(input.PurchasedAt) || len(receipt.Items) != 3 {
			t.Fatalf("receipt did not retain purchase identity: %+v", receipt)
		}
		for i, item := range receipt.Items {
			if !reflect.DeepEqual(item.ReceiptItem, input.Items[i]) {
				t.Fatalf("receipt %s line %d changed: %+v", fiscalNumber, i+1, item)
			}
		}
		if receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != small.ID ||
			receipt.Items[1].ProductID == nil || *receipt.Items[1].ProductID != large.ID || receipt.Items[2].ProductID != nil {
			t.Fatalf("receipt did not separate exact size and conflicting evidence: %+v", receipt.Items)
		}
		receipts = append(receipts, receipt)
		bodies = append(bodies, body)
	}
	if receipts[0].ID == receipts[1].ID || !reflect.DeepEqual(receipts[0].Items, receipts[1].Items) {
		t.Fatalf("same receipt contents did not produce two separate fiscal purchases: %+v", receipts)
	}
	var lotCount int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM inventory_lots WHERE account_id=$1`, owner).Scan(&lotCount); err != nil || lotCount != 0 {
		t.Fatalf("saving a receipt confirmed stock prematurely: lots=%d, error=%v", lotCount, err)
	}

	lotIDs := [2]map[string]bool{{}, {}}
	for i, receipt := range receipts {
		for item := range 2 {
			position := item + 1
			body := stockReceiptBody(receipt.ID, position)
			lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", body), http.StatusCreated)
			got := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", body), http.StatusOK)
			quantity := receipt.Items[item].QuantityMilli
			if lot.ID == "" || lotIDs[item][lot.ID] || lot.ReceiptID != receipt.ID || lot.ItemPosition != position ||
				lot.QuantityUnit != "piece" || lot.ReceivedQuantityMilli != quantity || lot.RemainingQuantityMilli != quantity || got != lot {
				t.Fatalf("confirming receipt %s line %d did not return one distinct lot: first=%+v replay=%+v", receipt.ID, position, lot, got)
			}
			lotIDs[item][lot.ID] = true
		}
		replayed := request(handler, http.MethodPost, "/v1/receipts", "", bodies[i])
		if got := decode[nutrition.Receipt](t, replayed, http.StatusOK); !reflect.DeepEqual(got, receipt) ||
			replayed.Header().Get("Location") != "/v1/receipts/"+receipt.ID {
			t.Fatalf("replayed receipt changed after confirming stock: %+v", got)
		}
	}

	for i, check := range []struct {
		query    string
		product  nutrition.Product
		quantity string
	}{{name + " 150 г", small, "2000"}, {name + " 300 г", large, "3000"}} {
		purchase := decode[nutrition.PurchasedProductResolution](t, request(handler, http.MethodGet,
			purchasedProductsPath+"?q="+url.QueryEscape(check.query), "", ""), http.StatusOK)
		if purchase.Status != "matched" || purchase.ProductID != check.product.ID || len(purchase.Candidates) != 1 ||
			!reflect.DeepEqual(purchase.Candidates[0].Product, check.product) {
			t.Fatalf("purchase search %q did not retain one exact package: %+v", check.query, purchase)
		}
		stock, err := store.ResolveCurrentStock(t.Context(), owner, check.query)
		if err != nil || stock.Status != "matched" || len(stock.Candidates) != 1 || stock.Candidates[0].ProductID != check.product.ID ||
			len(stock.Candidates[0].Lots) != 2 {
			t.Fatalf("stock search %q did not retain the two arrivals: %+v, error=%v", check.query, stock, err)
		}
		for _, lot := range stock.Candidates[0].Lots {
			if !lotIDs[i][lot.LotID] || lot.QuantityUnit != "piece" || lot.QuantityMilli != check.quantity {
				t.Fatalf("stock search %q mixed lot IDs, pack mass or number of pieces: %+v", check.query, lot)
			}
			delete(lotIDs[i], lot.LotID)
		}
	}

	var receiptCount, itemCount, productCount int
	if err := pool.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM food_receipts WHERE account_id=$1),
		(SELECT count(*) FROM food_receipt_items WHERE account_id=$1),
		(SELECT count(*) FROM inventory_lots WHERE account_id=$1),
		(SELECT count(*) FROM food_products WHERE account_id=$1)`, owner).Scan(&receiptCount, &itemCount, &lotCount, &productCount); err != nil ||
		receiptCount != 2 || itemCount != 6 || lotCount != 4 || productCount != 2 {
		t.Fatalf("unexpected persisted state: receipts=%d items=%d lots=%d products=%d error=%v", receiptCount, itemCount, lotCount, productCount, err)
	}
	after := readSnapshot()
	afterDay := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
	afterRevisions := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, revisionsPath, "", ""), http.StatusOK)
	if !reflect.DeepEqual(after, before) || !reflect.DeepEqual(afterDay, beforeDay) || !reflect.DeepEqual(afterRevisions, beforeRevisions) {
		t.Fatalf("receipt or arrival changed food records: snapshot=%+v day=%+v revisions=%+v", after, afterDay, afterRevisions)
	}
}
