package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestPurchasedMassSetLifecycleThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/set-lifecycle"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "set-lifecycle", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"set": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func() *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", "set")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	client := connect()
	rest := NewHandler(store, testSessions{account: owner})

	const query = "набор йогурт 2×150 г"
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{
		Name: "Йогурт вымышленный", Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
			Brand: "Вымышленная марка", Name: "Йогурт вымышленный", PackageQuantityMilli: 300000, PackageUnit: "g",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	nutrient := func(code, unit string, amount int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{
			NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		}
	}
	version, err := store.ConfirmProductComposition(ctx, owner, product.ID, "set-label", nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/yogurt-label",
		Nutrients: []nutrition.ProductNutrientInput{
			nutrient("energy", "kcal", 120000), nutrient("protein", "g", 7000),
			nutrient("fat", "g", 0), nutrient("carbohydrate", "g", 22000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)
	receipt, created, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "42", FP: "3"},
		PurchasedAt:    now.Add(-time.Hour),
		Items: []nutrition.ReceiptItem{{
			Name: "Набор йогурт вымышленный 2×150 г", Identity: product.Identity, QuantityUnit: "piece", QuantityMilli: 1000,
		}},
	})
	if err != nil || !created {
		t.Fatalf("seed yogurt receipt: created=%t, err=%v", created, err)
	}
	lot := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	history := func() packageResult {
		t.Helper()
		got := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": query}))
		if got.Evidence != "history_matched" || got.PortionGrams != 0 || got.LotsHasMore || len(got.ReceiptLots) != 1 ||
			got.ReceiptLots[0].LotID != lot.ID || got.ReceiptLots[0].ReceiptID != receipt.ID ||
			got.ReceiptLots[0].Position != 1 || got.ReceiptLots[0].QuantityMilli != 1000 || got.ReceiptLots[0].Unit != "piece" ||
			got.ReceiptLots[0].Variant == nil || got.ReceiptLots[0].Variant.PackageQuantityMilli != 300000 ||
			got.ReceiptLots[0].Variant.PackageUnit != "g" || got.ReceiptLots[0].PackageSource != "receipt_line" {
			t.Fatalf("wrong set purchase evidence: %+v", got)
		}
		return got
	}
	checkHalf := func(h packageResult) packageResult {
		t.Helper()
		got := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool,
			map[string]any{"lot_id": h.ReceiptLots[0].LotID, "fraction": packageFraction{1, 2}}))
		if got.Evidence != "receipt_lot" || got.PortionGrams != 150 || got.Lot == nil ||
			got.Lot.Product.ID != product.ID || got.Lot.LotID != lot.ID ||
			got.Lot.QuantityMilli != 1000 || got.Lot.Unit != "piece" {
			t.Fatalf("half must be 150 grams of one purchased set: %+v", got)
		}
		return got
	}
	firstHistory := history()
	half := checkHalf(firstHistory)
	checkStock := func(amount int64) nutrition.CurrentInventorySnapshot {
		t.Helper()
		list := decodeStockMealTool[nutrition.CurrentInventorySnapshot](t, callMCPTool(t, client, currentInventoryToolName, map[string]any{}))
		search := decodeStockMealTool[nutrition.CurrentInventorySnapshot](t, callMCPTool(t, client, currentInventoryToolName, map[string]any{"query": "йогурт"}))
		if list.Revision == "" || search.Revision != list.Revision || !reflect.DeepEqual(search.Items, list.Items) {
			t.Fatalf("list and search disagree: %+v / %+v", list, search)
		}
		if amount == 0 {
			if list.Status != "empty" || search.Status != "no_match" || len(list.Items) != 0 {
				t.Fatalf("finished set must be absent in current inventory: %+v / %+v", list, search)
			}
		} else if list.Status != "available" || search.Status != "matched" || len(list.Items) != 1 ||
			list.Items[0].LotID != lot.ID || list.Items[0].ProductID != product.ID || list.Items[0].QuantityMilli != fmt.Sprint(amount) ||
			list.Items[0].QuantityUnit != "piece" {
			t.Fatalf("wrong remaining set quantity %d: %+v / %+v", amount, list, search)
		}
		expectStockBalance(t, rest, lot.ID, amount)
		return list
	}
	initial := checkStock(1000)
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(before.Meals) != 0 {
		t.Fatal(before)
	}
	args := func(key string) map[string]any {
		return map[string]any{
			"idempotency_key": key, "name": product.Name, "date": day, "grams": half.PortionGrams,
			"product_id":  half.Lot.Product.ID,
			"stock_debit": map[string]any{"lot_id": half.Lot.LotID, "quantity_unit": "piece", "quantity_milli": "500"},
		}
	}
	firstArgs, secondArgs := args("first-yogurt-half"), args("second-yogurt-half")
	record := func(command map[string]any) recordedStockMeal {
		t.Helper()
		got := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", command))
		if got.Meal.ID == "" || got.Meal.Revision != 1 || got.Meal.Date != day || got.Meal.Grams != 150 ||
			!reflect.DeepEqual(got.Meal.CompositionVersionID, &version.ID) || !reflect.DeepEqual(got.Meal.ProteinMg, new(10500)) ||
			!reflect.DeepEqual(got.StockDebit, mcpStockDebitState{Status: "completed", Debit: &mcpStockDebit{
				LotID: lot.ID, QuantityUnit: "piece", QuantityMilli: "500",
			}}) {
			t.Fatalf("incorrect set portion receipt: %+v", got)
		}
		return got
	}
	first := record(firstArgs)
	remaining := checkStock(500)
	if remaining.Revision == initial.Revision {
		t.Fatal("first half did not change inventory revision")
	}
	client = connect()
	if replay := record(firstArgs); !reflect.DeepEqual(replay, first) {
		t.Fatalf("first half replay changed receipt: %+v", replay)
	}
	if replayStock := checkStock(500); replayStock.Revision != remaining.Revision {
		t.Fatal("first half replay changed inventory revision")
	}
	second := record(secondArgs)
	if second.Meal.ID == first.Meal.ID {
		t.Fatal("two independently consumed portions must have distinct IDs")
	}
	finished := checkStock(0)
	if finished.Revision == remaining.Revision {
		t.Fatal("second half did not change inventory revision")
	}
	client = connect()
	if replay := record(secondArgs); !reflect.DeepEqual(replay, second) {
		t.Fatalf("second half replay changed receipt: %+v", replay)
	}
	if replay := record(firstArgs); !reflect.DeepEqual(replay, first) {
		t.Fatalf("first half replay after exhaustion changed receipt: %+v", replay)
	}
	if replayStock := checkStock(0); replayStock.Revision != finished.Revision {
		t.Fatal("replay after exhaustion changed inventory revision")
	}
	afterHistory := history()
	if !reflect.DeepEqual(afterHistory, firstHistory) || !reflect.DeepEqual(checkHalf(afterHistory), half) {
		t.Fatal("receipt evidence changed after consuming the set")
	}
	overview := decodeStockMealTool[mcpWakeFoodDayOverview](t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": day}))
	n := overview.Nutrition
	if len(overview.Meals) != 2 || overview.Summary.MealCount != 2 || n.MealCount != 2 ||
		!reflect.DeepEqual(n.EnergyKcal.Known, new("360")) || !reflect.DeepEqual(n.ProteinMg.Known, new("21000")) ||
		!reflect.DeepEqual(n.FatG.Known, new("0")) || !reflect.DeepEqual(n.CarbohydrateG.Known, new("66")) {
		t.Fatalf("incorrect daily nutrition after two halves: %+v", overview)
	}
	seen := map[string]bool{}
	for _, meal := range overview.Meals {
		if meal.ID != first.Meal.ID && meal.ID != second.Meal.ID || seen[meal.ID] {
			t.Fatalf("unexpected or duplicated daily meal: %+v", meal)
		}
		seen[meal.ID] = true
	}
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(after.Meals) != 2 || after.Cursor != before.Cursor+2 {
		t.Fatalf("retries must create exactly two meal events: %+v", after)
	}
}
