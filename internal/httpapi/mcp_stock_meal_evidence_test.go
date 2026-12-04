package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

func TestStockMealEvidenceSeparatesExactEstimatedAndUnknownThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	rest := NewHandler(store, testSessions{account: owner})
	const resource, issuer = "https://mcp.example.test/mcp", "https://auth.example.test/realms/evidence"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "meal-evidence-client", Resource: resource}
	if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)", issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	mcpHandler, err := NewOAuthMCPHandler(store, resource, issuer, oauthReadTestVerifier{
		"evidence-token": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes},
	}, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "evidence-token")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	const name = "Тестовый натуральный йогурт"
	smallVariant := nutrition.ProductVariant{Brand: "Заря", Name: name, PackageQuantityMilli: 150_000, PackageUnit: "g"}
	largeVariant := smallVariant
	largeVariant.PackageQuantityMilli = 300_000
	createCard := func(identity nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		body := encode(nutrition.CreateProduct{Name: name, Identity: &identity})
		return decode[nutrition.Product](t, request(rest, http.MethodPost, "/v1/products", "", body), http.StatusCreated)
	}
	small := createCard(nutrition.ProductIdentity{GTIN: "036000291452", Variant: &smallVariant})
	large := createCard(nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &largeVariant})
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)
	receipt := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "",
		encode(nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "581", FD: "582", FP: "583"},
			PurchasedAt:    now.Add(-time.Hour),
			Items: []nutrition.ReceiptItem{
				{Name: name, Identity: small.Identity, QuantityMilli: 2000, QuantityUnit: "piece"},
				{Name: name, Identity: large.Identity, QuantityMilli: 1000, QuantityUnit: "piece"},
				{Name: name, Identity: large.Identity, QuantityMilli: 1000, QuantityUnit: "piece"},
			},
		})), http.StatusCreated)
	var lots [3]nutrition.StockLot
	for index := range lots {
		lots[index] = decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "",
			stockReceiptBody(receipt.ID, index+1)), http.StatusCreated)
	}
	versionPath := "/v1/products/" + small.ID + "/composition-versions"
	version := decode[productCompositionResponse](t, request(rest, http.MethodPost, versionPath,
		"confirm-small-protein", confirmationBody), http.StatusCreated)
	const estimateSource = "https://example.test/label-300g"
	label := decode[nutrition.PackageReading](t, request(rest, http.MethodPost, "/v1/products/"+large.ID+"/package-readings",
		"capture-large-estimate", encode(nutrition.PackageReadingInput{
			PackageRevision: "synthetic-300g", Identity: *large.Identity,
			Panels: []packagelabel.Panel{{Side: "back", SourceURL: estimateSource, Text: "На 100 г\nБелок 8,2 г"}},
		})), http.StatusCreated)
	for range 2 {
		if processed, err := store.ProcessNextNutrientSearch(ctx); err != nil || !processed {
			t.Fatalf("local nutrient search did not process both purchases: processed=%v error=%v", processed, err)
		}
	}
	search := decode[nutrition.NutrientSearch](t, request(rest, http.MethodGet, "/v1/products/"+large.ID+"/nutrient-search", "", ""), http.StatusOK)
	if search.Status != "found" || search.PackageReadingID == nil || *search.PackageReadingID != label.ID || search.CompositionVersionID != nil {
		t.Fatalf("estimate should come from the large package label, without a confirmed composition: %+v", search)
	}

	purchases := decode[nutrition.PurchasedProductResolution](t, request(rest, http.MethodGet,
		purchasedProductsPath+"?q="+url.QueryEscape(name), "", ""), http.StatusOK)
	if purchases.Status != "ambiguous" || purchases.ProductID != "" || purchases.Question != "Какой вариант записать?" ||
		purchases.HasMore || len(purchases.Candidates) != 2 {
		t.Fatalf("generic purchase search did not offer exactly one clarification: %+v", purchases)
	}
	purchaseIDs := map[string]bool{small.ID: true, large.ID: true}
	for _, candidate := range purchases.Candidates {
		delete(purchaseIDs, candidate.Product.ID)
	}
	if len(purchaseIDs) != 0 {
		t.Fatalf("generic purchase search did not offer both exact cards: %+v", purchases)
	}
	resolve := func(query string) nutrition.CurrentStockResolution {
		t.Helper()
		return decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": query}))
	}
	allStock := resolve(name)
	if allStock.Status != "ambiguous" || allStock.HasMore || len(allStock.Candidates) != 2 {
		t.Fatalf("generic stock search did not retain both variants: %+v", allStock)
	}
	expectExactStock := func(query, productID string, expected []nutrition.StockLot) {
		t.Helper()
		exact := resolve(name + query)
		if exact.Status != "matched" || len(exact.Candidates) != 1 || exact.Candidates[0].ProductID != productID ||
			len(exact.Candidates[0].Lots) != len(expected) {
			t.Fatalf("exact stock search %q resolved the wrong card or lots: %+v", query, exact)
		}
		want := make(map[string]bool, len(expected))
		for _, lot := range expected {
			want[lot.ID] = true
		}
		for _, candidate := range exact.Candidates[0].Lots {
			if !want[candidate.LotID] {
				t.Fatalf("exact stock search %q returned duplicate or unrelated lot: %+v", query, candidate)
			}
			delete(want, candidate.LotID)
		}
	}
	expectExactStock(" 150 г", small.ID, lots[:1])
	expectExactStock(" 300 г", large.ID, lots[1:])
	readSnapshot := func() nutrition.SyncSnapshot {
		t.Helper()
		return decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	}
	if before := readSnapshot(); before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("looking up purchases or stock changed the food history: %+v", before)
	}
	for _, lot := range lots {
		expectStockBalance(t, rest, lot.ID, lot.ReceivedQuantityMilli)
	}

	recording := func(key, name string, grams int) map[string]any {
		return map[string]any{"idempotency_key": key, "name": name, "date": day, "grams": grams}
	}
	const portionName, unknownName = "Йогурт из упаковки 150 г", "Кусок домашнего хлеба"
	known := recording("confirmed-evidence", portionName, 150)
	known["product_id"] = small.ID
	known["stock_debit"] = map[string]any{"lot_id": lots[0].ID, "quantity_milli": "1000", "quantity_unit": "piece"}
	estimated := recording("estimate-without-lot", "Йогурт из упаковки 300 г", 125)
	estimated["product_id"], estimated["stock_debit_pending_reason"] = large.ID, "lot_unknown"
	command := map[string]any{"items": []map[string]any{
		{"recording": known}, {"recording": estimated}, {"recording": recording("unknown-protein", unknownName, 80)},
	}}
	write := func() recordMealItemsResult {
		t.Helper()
		return decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, client, "record_meal_items", command))
	}
	saved := write()
	if len(saved.Items) != 3 {
		t.Fatalf("one call did not record the three supplied items: %+v", saved)
	}
	wantDebits := []nutrition.StockDebitState{
		{Status: "completed", Debit: &nutrition.StockDebit{LotID: lots[0].ID, QuantityMilli: 1000, QuantityUnit: "piece"}},
		{Status: "pending", Reason: "lot_unknown"},
		{Status: "not_requested"},
	}
	for i, item := range saved.Items {
		if item.Status != "recorded" || item.Recording == nil || item.Recording.Meal.ID == "" ||
			!reflect.DeepEqual(item.Recording.StockDebit, stockDebitResult(wantDebits[i])) {
			t.Fatalf("item %d did not commit expected facts in one call: %+v", i, item)
		}
		meal := item.Recording.Meal
		path := "/v1/meals/" + meal.ID
		mcpRead := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "get_meal", map[string]any{"meal_id": meal.ID}))
		restRead := decode[nutrition.Meal](t, request(rest, http.MethodGet, path, "", ""), http.StatusOK)
		if !reflect.DeepEqual(mcpRead, meal) || !reflect.DeepEqual(restRead, meal) {
			t.Fatalf("MCP and REST disagree with saved item %d: saved=%+v MCP=%+v REST=%+v", i, meal, mcpRead, restRead)
		}
		expectMealStockDebit(t, request(rest, http.MethodGet, path+"/stock-debit", "", ""), wantDebits[i])
	}

	exactMeal, estimateMeal, unknownMeal := saved.Items[0].Recording.Meal, saved.Items[1].Recording.Meal, saved.Items[2].Recording.Meal
	if exactMeal.Grams != 150 || exactMeal.ProductID == nil || *exactMeal.ProductID != small.ID ||
		exactMeal.ProteinMg == nil || *exactMeal.ProteinMg != 18000 || exactMeal.CompositionVersionID == nil ||
		*exactMeal.CompositionVersionID != version.ID || exactMeal.ProteinEstimate != nil {
		t.Fatalf("known meal did not retain the confirmed composition: %+v", exactMeal)
	}
	if source := decode[productCompositionResponse](t, request(rest, http.MethodGet, versionPath+"/"+*exactMeal.CompositionVersionID,
		"", ""), http.StatusOK); !reflect.DeepEqual(source, version) || source.SourceURL != "https://example.test/verified-label" {
		t.Fatalf("confirmed meal lost the source of its composition: %+v", source)
	}
	if estimateMeal.Grams != 125 || estimateMeal.ProductID == nil || *estimateMeal.ProductID != large.ID ||
		estimateMeal.ProteinMg != nil || estimateMeal.ProteinMgPer100g != nil || estimateMeal.CompositionVersionID != nil ||
		!reflect.DeepEqual(estimateMeal.ProteinEstimate, &nutrition.ProteinEstimate{ProteinMgPer100g: new(8200), SourceURL: estimateSource}) ||
		!reflect.DeepEqual(estimateMeal.EstimatedProteinMg, &nutrition.AmountRange{Min: 10250, Max: 10250}) {
		t.Fatalf("pending meal did not distinguish estimate from confirmed protein: %+v", estimateMeal)
	}
	if unknownMeal.Name != unknownName || unknownMeal.Grams != 80 || unknownMeal.ProductID != nil || unknownMeal.CompositionVersionID != nil ||
		unknownMeal.ProteinMg != nil || unknownMeal.ProteinMgPer100g != nil || unknownMeal.ProteinEstimate != nil ||
		unknownMeal.EstimatedProteinMg != nil {
		t.Fatalf("unknown meal acquired facts not supplied by the user: %+v", unknownMeal)
	}
	readTotal := func() nutrition.Summary {
		t.Helper()
		total := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
		mcpReport := decodeStockMealTool[dailyProteinChangeResult](t, callMCPTool(t, client, dailyProteinChangeTool, map[string]any{"date": day}))
		if !reflect.DeepEqual(mcpReport.CurrentSummary, total) {
			t.Fatalf("MCP and REST disagree on the day total: MCP=%+v REST=%+v", mcpReport.CurrentSummary, total)
		}
		return total
	}
	wantTotal := nutrition.Summary{
		Date: day, MealCount: 3, ProteinCount: 1, KnownProtein: new(int64(18000)),
		EstimatedProteinMg: &nutrition.AmountRange{Min: 10250, Max: 10250}, TotalProteinMg: &nutrition.AmountRange{Min: 28250, Max: 28250},
	}
	if total := readTotal(); !reflect.DeepEqual(total, wantTotal) {
		t.Fatalf("day total did not preserve the separate protein contributions: got=%+v want=%+v", total, wantTotal)
	}
	after := readSnapshot()
	if after.Cursor != 3 || len(after.Meals) != 3 {
		t.Fatalf("unexpected food history after a single batch: %+v", after)
	}
	if replay := write(); !reflect.DeepEqual(replay, saved) {
		t.Fatalf("retry changed the saved meal/debit receipts: %+v", replay)
	}
	if replayed := readSnapshot(); !reflect.DeepEqual(replayed, after) {
		t.Fatalf("retry changed food history or advanced its cursor: %+v", replayed)
	}
	if total := readTotal(); !reflect.DeepEqual(total, wantTotal) {
		t.Fatalf("retry changed the day total: %+v", total)
	}
	for _, lot := range lots {
		expectStockBalance(t, rest, lot.ID, 1000)
	}
	var debits, pending int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1),
		(SELECT count(*) FROM meal_pending_stock_debits WHERE account_id=$1)`, owner).Scan(&debits, &pending); err != nil ||
		debits != 1 || pending != 1 {
		t.Fatalf("expected one debit and one unresolved lot after replay: debits=%d pending=%d error=%v", debits, pending, err)
	}
}
