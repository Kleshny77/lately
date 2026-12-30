package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestExplicitPurchasedSetHistoryThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/set-history"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "set-history", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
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
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "set")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rest := NewHandler(store, testSessions{account: owner})

	receive := func(number int, name, cardName, variantName, unit string, size, quantity int64) nutrition.StockLot {
		t.Helper()
		item := nutrition.ReceiptItem{Name: name, QuantityUnit: unit, QuantityMilli: quantity}
		if size > 0 {
			item.Identity = &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
				Brand: "Вымышленная марка", Name: variantName, PackageQuantityMilli: size, PackageUnit: "ml",
			}}
			if _, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: cardName, Identity: item.Identity}); err != nil {
				t.Fatal(err)
			}
		}
		receipt, created, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: fmt.Sprint(number), FP: "3"},
			PurchasedAt:    time.Now().UTC().Add(-time.Hour), Items: []nutrition.ReceiptItem{item},
		})
		if err != nil || !created {
			t.Fatalf("seed receipt %d: created=%t, err=%v", number, created, err)
		}
		return decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	}
	set := receive(1, "Набор энергетик север Zero 2 × 0,45 л", "Энергетик север Zero", "Север Zero", "piece", 900000, 1000)
	if _, _, err := store.AdjustStockLot(ctx, owner, "finish-set", set.ID, nutrition.AdjustStockLot{QuantityUnit: "piece", QuantityMilli: 1000}); err != nil {
		t.Fatal(err)
	}
	receive(2, "Энергетик запад Zero 450 мл", "Энергетик запад Zero", "Запад Zero", "piece", 450000, 2000)
	receive(3, "Энергетик восток Zero 900 мл", "Энергетик восток Zero", "Восток Zero", "piece", 900000, 1000)
	receive(4, "Набор энергетик юг Zero 3×300 мл", "Энергетик юг Zero", "Юг Zero", "piece", 900000, 1000)
	receive(5, "Набор энергетик голубика Zero 2×450 мл", "Энергетик голубика с сахаром", "Голубика с сахаром", "piece", 900000, 1000)
	receive(6, "Набор энергетик киви Zero 2×450 мл", "", "", "piece", 0, 1000)
	receive(7, "Набор энергетик ежевика Zero 2×450 мл", "Энергетик ежевика Zero", "Ежевика Zero", "piece", 450000, 1000)
	noSugarLabel := receive(8, "Набор энергетик малина 2×450 мл", "Энергетик малина Zero", "Малина Zero", "piece", 900000, 1000)
	receive(9, "Йогурт набор ягода Zero 2×450 мл", "Энергетик груша Zero", "Груша Zero", "piece", 900000, 1000)
	receive(10, "Набор энергетик гранат Zero 2×450 мл", "Энергетик гранат Zero", "Гранат Zero", "ml", 900000, 900000)
	receive(11, "Набор энергетик груша Zero 2×450 мл", "Йогурт груша Zero", "Йогурт груша Zero", "piece", 900000, 1000)

	for _, query := range []string{
		"набор энергетик зеро 2 × 450 мл", "энергос набор без сахара 2х0,45 л?", "набор энергетик Zero 2X450ml", "набор энергетик Zero 2*450 мл",
	} {
		history := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": query}))
		resolution := decode[nutrition.PurchasedProductResolution](t, request(rest, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(query), "", ""), http.StatusOK)
		if history.Evidence != "history_matched" || len(history.ReceiptLots) != 1 || history.ReceiptLots[0].LotID != set.ID ||
			history.ReceiptLots[0].PackageSource != "receipt_line" || history.ReceiptLots[0].Variant == nil ||
			history.ReceiptLots[0].Variant.PackageQuantityMilli != 900000 || history.ReceiptLots[0].QuantityMilli != 1000 ||
			history.PortionGrams != 0 || len(history.Candidates) != 1 || resolution.Status != "matched" ||
			!reflect.DeepEqual(history.Candidates, resolution.Candidates) {
			t.Fatalf("%q: history %+v, REST %+v", query, history, resolution)
		}
		for _, tool := range []string{currentInventoryToolName, "resolve_current_stock"} {
			field := "query"
			if tool == currentInventoryToolName {
				field = "q"
			}
			expectMCPToolError(t, callMCPTool(t, client, tool, map[string]any{"query": query}), apiError{Code: "invalid_request", Field: field})
		}
	}
	// The receipt establishes exactly 900 ml per purchased set, not its mass.
	half := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{
		"lot_id": set.ID, "fraction": packageFraction{1, 2},
	}))
	if half.Evidence != "receipt_lot" || half.PortionGrams != 0 || half.Lot == nil ||
		half.Lot.LotID != set.ID || half.Lot.ReceiptVariant == nil ||
		half.Lot.ReceiptVariant.PackageQuantityMilli != 900000 || half.Lot.ReceiptVariant.PackageUnit != "ml" {
		t.Fatalf("half of a 900 ml set must not imply grams: %+v", half)
	}
	// A general set query must still exclude conflicting or unrelated cards,
	// while a receipt without a sugar label may satisfy an unqualified query.
	query := "набор энергетик 2 × 450 мл"
	history := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": query}))
	resolution := decode[nutrition.PurchasedProductResolution](t, request(rest, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(query), "", ""), http.StatusOK)
	if history.Evidence != "history_ambiguous" || len(history.ReceiptLots) != 2 || len(history.Candidates) != 2 ||
		history.ReceiptLots[0].LotID != set.ID && history.ReceiptLots[1].LotID != set.ID ||
		history.ReceiptLots[0].LotID != noSugarLabel.ID && history.ReceiptLots[1].LotID != noSugarLabel.ID ||
		resolution.Status != "ambiguous" || !reflect.DeepEqual(history.Candidates, resolution.Candidates) {
		t.Fatalf("unqualified set query: history %+v, REST %+v", history, resolution)
	}
	for _, query := range []string{"энергетик 2 × 450 мл", "набор 2 × 450 мл", "набор энергетик 2 × 0 мл", "набор энергетик 2 × 3 × 150 мл"} {
		expectMCPToolError(t, callMCPTool(t, client, packageTool, map[string]any{"query": query}), apiError{Code: "invalid_request", Field: "query"})
		expectStatus(t, request(rest, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(query), "", ""), http.StatusBadRequest)
	}
}
