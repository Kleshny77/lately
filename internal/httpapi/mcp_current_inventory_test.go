package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestCompactCurrentInventoryThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/stock"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "compact-stock", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"stock": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "stock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rest := NewHandler(store, testSessions{account: owner})

	read := func(args map[string]any) nutrition.CurrentInventorySnapshot {
		t.Helper()
		got := decodeStockMealTool[nutrition.CurrentInventorySnapshot](t, callMCPTool(t, client, currentInventoryToolName, args))
		if got.Revision == "" {
			t.Fatal("snapshot has no revision")
		}
		return got
	}
	now := time.Now().UTC()
	receive := func(number, variant string, at time.Time, size int64, identify bool) nutrition.StockLot {
		t.Helper()
		item := nutrition.ReceiptItem{Name: "Энергетик " + variant, QuantityUnit: "piece", QuantityMilli: 2000}
		if identify {
			item.Identity = &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
				Brand: "Вымышленная марка", Name: "Энергетик " + variant, PackageQuantityMilli: size, PackageUnit: "ml",
			}}
			if _, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: item.Name, Identity: item.Identity}); err != nil {
				t.Fatal(err)
			}
		}
		receipt, created, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: number, FP: "3"},
			PurchasedAt:    at, Items: []nutrition.ReceiptItem{item},
		})
		if err != nil || !created {
			t.Fatalf("seed receipt: created=%t, err=%v", created, err)
		}
		return decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	}
	old := receive("51", "Старая вишня", now.Add(-72*time.Hour), 500000, true)
	if _, _, err := store.AdjustStockLot(ctx, owner, "finish-old", old.ID, nutrition.AdjustStockLot{QuantityUnit: "piece", QuantityMilli: 2000}); err != nil {
		t.Fatal(err)
	}
	bare := read(map[string]any{"query": "энергетик"})
	if len(bare.Items) != 0 {
		t.Fatalf("closed historical lot appeared in current stock: %+v", bare)
	}
	fresh := receive("52", "Ягода зеро", now.Add(-time.Hour), 450000, true)
	list := read(map[string]any{})
	search := read(map[string]any{"query": "энергоса"})
	if search.Status != "matched" || len(search.Items) != 1 || search.Items[0].LotID != fresh.ID ||
		search.Revision != list.Revision || !reflect.DeepEqual(search.Items, list.Items) || search.Revision == bare.Revision {
		t.Fatalf("list and search must find the same fresh lot: list=%+v search=%+v", list, search)
	}
	other := receive("53", "Цитрус", now.Add(-time.Minute), 330000, true)
	if both := read(map[string]any{"query": "энергетик"}); both.Status != "ambiguous" || len(both.Items) != 2 {
		t.Fatalf("two verified variants must stay ambiguous: %+v", both)
	}
	for _, query := range []string{"энергос без сахара", "энергетика без сахара 450 мл", "энергетик zero"} {
		sugarFree := read(map[string]any{"query": query})
		if sugarFree.Revision != read(map[string]any{}).Revision || sugarFree.Status != "matched" ||
			len(sugarFree.Items) != 1 || sugarFree.Items[0].LotID != fresh.ID {
			t.Fatalf("%q must select only the explicitly labelled variant: %+v", query, sugarFree)
		}
	}
	if wrongSize := read(map[string]any{"query": "энергос без сахара 330 мл"}); len(wrongSize.Items) != 0 {
		t.Fatalf("sugar-free search substituted another size: %+v", wrongSize)
	}
	page := read(map[string]any{"limit": 1})
	if !page.HasMore || page.NextOffset == nil || len(page.Items) != 1 {
		t.Fatalf("expected a bounded page: %+v", page)
	}
	next := read(map[string]any{"limit": 1, "offset": *page.NextOffset, "expected_revision": page.Revision})
	if next.Revision != page.Revision || len(next.Items) != 1 || next.Items[0].LotID == page.Items[0].LotID {
		t.Fatalf("invalid second page: %+v", next)
	}

	action := map[string]any{
		"idempotency_key": "drink-one", "name": "Вымышленный энергетик", "date": now.Format(time.DateOnly), "grams": 450,
		"stock_debit": map[string]any{"lot_id": fresh.ID, "quantity_milli": "1000", "quantity_unit": "piece"},
	}
	record := func() recordedStockMeal {
		t.Helper()
		return decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", action))
	}
	written := record()
	if repeat := record(); !reflect.DeepEqual(repeat, written) {
		t.Fatalf("replayed drink changed receipt: %+v", repeat)
	}
	expectStockBalance(t, rest, fresh.ID, 1000)
	expectStockBalance(t, rest, other.ID, 2000)
	changed := read(map[string]any{"expected_revision": page.Revision})
	if changed.Status != "revision_changed" || changed.Revision == page.Revision || len(changed.Items) != 0 {
		t.Fatalf("did not reject a stale revision: %+v", changed)
	}
	corrected := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion",
		correctionArguments(written.Meal.ID, 300, written.Meal.Revision, "correct-drink-grams")))
	if corrected.Grams != 300 || corrected.Revision != written.Meal.Revision+1 {
		t.Fatalf("unexpected nutrition correction: %+v", corrected)
	}
	expectStockBalance(t, rest, fresh.ID, 1000)
	path := fmt.Sprintf("/v1/meals/%s?revision=%d", corrected.ID, corrected.Revision)
	for range 2 {
		expectStatus(t, request(rest, http.MethodDelete, path, "undo-drink", ""), http.StatusNoContent)
	}
	expectStockBalance(t, rest, fresh.ID, 2000)
	result := read(map[string]any{"query": "энергетика 450 мл"})
	if result.Status != "matched" || len(result.Items) != 1 || result.Items[0].LotID != fresh.ID || result.Items[0].QuantityMilli != "2000" {
		t.Fatalf("package search after undo returned %+v", result)
	}
	unknown := receive("54", "Сирень без карточки", now.Add(-time.Minute), 250000, false)
	unlinked := read(map[string]any{"query": "сирень"})
	if unlinked.Status != "needs_check" || len(unlinked.Items) != 1 || unlinked.Items[0].LotID != unknown.ID ||
		unlinked.Items[0].QuantityMilli != "2000" || unlinked.Items[0].ProductID != "" {
		t.Fatalf("known receipt quantity must not imply a verified identity: %+v", unlinked)
	}
	secondZero := receive("55", "Киви без сахара", now.Add(-time.Minute), 500000, true)
	if both := read(map[string]any{"query": "энергетик без сахара"}); both.Status != "ambiguous" || len(both.Items) != 2 {
		t.Fatalf("sugar-free search guessed between %s and %s: %+v", fresh.ID, secondZero.ID, both)
	}
	ingredient, err := store.CreateProduct(ctx, owner, "Синтетическая крупа")
	if err != nil {
		t.Fatal(err)
	}
	grain, created, err := store.ReceiveManualStockLot(ctx, owner, "buy-grain", nutrition.CreateManualStockLot{
		ProductID: ingredient.ID, PurchasedAt: now.Add(-time.Hour), QuantityMilli: 100000, QuantityUnit: "g",
	})
	if err != nil || !created {
		t.Fatalf("seed recipe ingredient: created=%t, err=%v", created, err)
	}
	beforeCooking := read(map[string]any{"query": "крупа"})
	batchBody := fmt.Sprintf(`{"name":"Тестовый гарнир","yield_grams":100,"ingredients":[{"lot_id":%q,"quantity_milli":50000,"quantity_unit":"g"}]}`, grain.ID)
	for range 2 {
		expectStatus(t, request(rest, http.MethodPost, preparedBatchesPath, "cook-grain", batchBody), http.StatusCreated)
	}
	afterCooking := read(map[string]any{"query": "крупа"})
	if afterCooking.Revision == beforeCooking.Revision || len(afterCooking.Items) != 1 || afterCooking.Items[0].QuantityMilli != "50000" {
		t.Fatalf("cooking and retry did not yield one stock debit: %+v", afterCooking)
	}
	contradictory, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{
		Name: "Энергетик Морошка без сахара",
		Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
			Brand: "Вымышленная марка", Name: "Морошка с сахаром", PackageQuantityMilli: 600000, PackageUnit: "ml",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, created, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "56", FP: "3"},
		PurchasedAt:    now.Add(-time.Hour), Items: []nutrition.ReceiptItem{{
			Name: "Энергетик Морошка", Identity: contradictory.Identity, QuantityUnit: "piece", QuantityMilli: 1000,
		}},
	})
	if err != nil || !created || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != contradictory.ID {
		t.Fatalf("seed contradicting card receipt: %+v, created=%t, err=%v", receipt, created, err)
	}
	conflictLot := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	for _, query := range []string{"", "энергос", "морошка", "морошка 600 мл"} {
		got := read(map[string]any{"query": query})
		if slices.ContainsFunc(got.Items, func(item nutrition.CurrentInventoryItem) bool {
			return item.LotID == conflictLot.ID
		}) || !slices.Contains(got.CheckReasons, "package_conflict") {
			t.Fatalf("query %q presented a conflict as available: %+v", query, got)
		}
	}
	expectStockBalance(t, rest, conflictLot.ID, 1000)
}
