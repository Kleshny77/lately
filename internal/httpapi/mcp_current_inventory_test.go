package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	fresh := receive("52", "Ягода зеро 0,45 л", now.Add(-time.Hour), 450000, true)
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
	history := func(q string) packageResult {
		t.Helper()
		h := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": q}))
		r := decode[nutrition.PurchasedProductResolution](t, request(rest, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(q), "", ""), http.StatusOK)
		if h.Evidence != "history_"+r.Status || len(h.Candidates) != len(r.Candidates) || len(r.Candidates) > 0 && !reflect.DeepEqual(h.Candidates, r.Candidates) || h.PortionGrams != 0 {
			t.Fatalf("history mismatch %q: %+v %+v", q, h, r)
		}
		return h
	}
	// Equivalent litre and millilitre spellings must select the same exact lot
	// through all three OAuth MCP read paths, even with another size in stock.
	for _, spec := range []struct {
		baseline string
		queries  []string
		lotID    string
	}{
		{"энергетик 450 мл", []string{"энергетик 0,45 л?", "энергетик 0.45l"}, fresh.ID},
		{"энергетик 330 мл", []string{"энергетик 0,33л", "энергетик 0.33 L!"}, other.ID},
	} {
		expectedCurrent := read(map[string]any{"query": spec.baseline})
		resolve := func(q string) nutrition.CurrentStockResolution {
			t.Helper()
			return decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": q}))
		}
		expectedResolve := resolve(spec.baseline)
		expectedHistory := history(spec.baseline)
		if expectedCurrent.Status != "matched" || len(expectedCurrent.Items) != 1 || expectedCurrent.Items[0].LotID != spec.lotID ||
			expectedResolve.Status != "matched" || len(expectedResolve.Candidates) != 1 || len(expectedResolve.Candidates[0].Lots) != 1 || expectedResolve.Candidates[0].Lots[0].LotID != spec.lotID ||
			expectedHistory.Evidence != "history_matched" || len(expectedHistory.ReceiptLots) != 1 || expectedHistory.ReceiptLots[0].LotID != spec.lotID {
			t.Fatalf("%q did not distinguish package sizes: %+v / %+v / %+v", spec.baseline, expectedCurrent, expectedResolve, expectedHistory)
		}
		for _, query := range spec.queries {
			if got := read(map[string]any{"query": query}); !reflect.DeepEqual(got, expectedCurrent) {
				t.Errorf("current %q: %+v, want %+v", query, got, expectedCurrent)
			}
			if got := resolve(query); !reflect.DeepEqual(got, expectedResolve) {
				t.Errorf("resolve %q: %+v, want %+v", query, got, expectedResolve)
			}
			if got := history(query); !reflect.DeepEqual(got, expectedHistory) {
				t.Errorf("history %q: %+v, want %+v", query, got, expectedHistory)
			}
		}
	}
	exact := history("Энергетик Ягода зеро 450 мл")
	if len(exact.ReceiptLots) != 1 || exact.ReceiptLots[0].LotID != fresh.ID || len(exact.Candidates) != 1 {
		t.Fatal(exact)
	}
	if h := history("энергоса"); len(h.ReceiptLots) != 3 || h.Evidence != "history_ambiguous" {
		t.Errorf("history lost purchases: %+v", h)
	}
	if h := history("энергос без сахара 330 мл"); len(h.ReceiptLots)+len(h.Candidates) != 0 {
		t.Fatal(h)
	}
	for _, query := range []string{"энергетический напиток зеро 450 мл?", "энергос без сахара", "энергетика без сахара 450 мл", "энергос без сахара 450 мл", "энергос зеро 450 мл", "энергетик zero"} {
		if h := history(query); !reflect.DeepEqual(h, exact) || !reflect.DeepEqual(history(query), h) {
			t.Errorf("receipt mismatch %q: %+v", query, h)
		}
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
	for _, q := range []string{"морошка", "энергетик морошка без сахара", "энергос 600 мл"} {
		if h := history(q); len(h.Candidates)+len(h.ReceiptLots) != 0 {
			t.Fatalf("conflicting receipt %q: %+v", q, h)
		}
	}
	if h := history("энергос без сахара"); h.Evidence != "history_ambiguous" || len(h.ReceiptLots) != 2 || len(h.Candidates) != 2 {
		t.Fatal(h)
	}
	for _, query := range []string{"", "энергос", "морошка", "морошка 600 мл"} {
		got := read(map[string]any{"query": query})
		if slices.ContainsFunc(got.Items, func(item nutrition.CurrentInventoryItem) bool {
			return item.LotID == conflictLot.ID
		}) || !slices.Contains(got.CheckReasons, "package_conflict") {
			t.Fatalf("query %q presented a conflict as available: %+v", query, got)
		}
	}
	expectStockBalance(t, rest, conflictLot.ID, 1000)
	availableConflict := read(map[string]any{"query": "морошка"})
	reviewConflict := read(map[string]any{"query": "морошка", "mode": "review"})
	if reviewConflict.Revision != availableConflict.Revision || len(reviewConflict.Items) != 0 ||
		len(reviewConflict.ReviewItems) != 1 || reviewConflict.ReviewItems[0].LotID != conflictLot.ID ||
		reviewConflict.ReviewItems[0].Reason != "package_conflict" || reviewConflict.ReviewItems[0].QuantityMilli != "" {
		t.Fatalf("conflicting receipt must be review-only: %+v", reviewConflict)
	}
	count, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
		Name: ingredient.Name, QuantityMilli: new(int64(25000)), QuantityUnit: "g", CountedAt: time.Now().UTC(),
	})
	if err != nil || !created {
		t.Fatalf("seed count: %+v created=%t err=%v", count, created, err)
	}
	availableCount := read(map[string]any{"query": "крупа"})
	if len(availableCount.Items) != 0 || !availableCount.NeedsCheck {
		t.Fatalf("unallocated count must not duplicate the old lot: %+v", availableCount)
	}
	reviewCount := read(map[string]any{"mode": "review", "query": "крупа", "limit": 1})
	if reviewCount.Revision != availableCount.Revision || !reviewCount.HasMore || reviewCount.NextOffset == nil ||
		len(reviewCount.ReviewItems) != 1 || len(reviewCount.Items) != 0 {
		t.Fatalf("review count is not a bounded disjoint view: %+v", reviewCount)
	}
	secondReview := read(map[string]any{"mode": "review", "query": "крупа", "limit": 1,
		"offset": *reviewCount.NextOffset, "expected_revision": reviewCount.Revision})
	if secondReview.Revision != reviewCount.Revision || len(secondReview.ReviewItems) != 1 || secondReview.HasMore {
		t.Fatalf("invalid review second page: %+v", secondReview)
	}
	rows := append(append([]nutrition.CurrentInventoryReviewItem{}, reviewCount.ReviewItems...), secondReview.ReviewItems...)
	observation := slices.ContainsFunc(rows, func(row nutrition.CurrentInventoryReviewItem) bool {
		return row.CountID == count.ID && row.Source == "physical_count" && row.QuantityMilli == "25000" &&
			row.QuantityUnit == "g" && row.ObservedAt.Equal(count.CountedAt) && row.LotID == ""
	})
	covered := slices.ContainsFunc(rows, func(row nutrition.CurrentInventoryReviewItem) bool {
		return row.LotID == grain.ID && row.Reason == "physical_count_covers_lot" && row.QuantityMilli == ""
	})
	if !observation || !covered {
		t.Fatalf("observed count and covered lot must stay distinct: %+v", rows)
	}
	if _, _, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
		Name: ingredient.Name, QuantityMilli: new(int64(24000)), QuantityUnit: "g", CountedAt: count.CountedAt.Add(time.Microsecond),
	}); err != nil {
		t.Fatal(err)
	}
	stale := read(map[string]any{"mode": "review", "query": "крупа", "expected_revision": reviewCount.Revision})
	if stale.Status != "revision_changed" || len(stale.ReviewItems) != 0 || len(stale.Items) != 0 {
		t.Fatalf("stale review page accepted: %+v", stale)
	}
	expectMCPToolError(t, callMCPTool(t, client, currentInventoryToolName, map[string]any{"mode": "unknown"}),
		apiError{Code: "invalid_request", Field: "mode"})
	zeroObservation, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
		Name: "Вымышленный лимон", QuantityMilli: new(int64(0)), QuantityUnit: "piece", CountedAt: time.Now().UTC(),
	})
	if err != nil || !created {
		t.Fatalf("seed zero count: %+v created=%t err=%v", zeroObservation, created, err)
	}
	zeroReview := read(map[string]any{"mode": "review", "query": "лимон"})
	if zeroReview.NeedsCheck || zeroReview.Status != "observations" || len(zeroReview.ReviewItems) != 1 ||
		zeroReview.ReviewItems[0].CountID != zeroObservation.ID || zeroReview.ReviewItems[0].QuantityMilli != "0" {
		t.Fatalf("known zero must stay an observation without becoming stock: %+v", zeroReview)
	}
	if zeroAvailable := read(map[string]any{"query": "лимон"}); zeroAvailable.NeedsCheck ||
		len(zeroAvailable.Items) != 0 || zeroAvailable.Revision != zeroReview.Revision {
		t.Fatalf("zero observation changed available stock: %+v", zeroAvailable)
	}
	numbered := receive("57", "2", now.Add(-time.Minute), 450000, true)
	if got := read(map[string]any{"query": "энергос 2 450 мл"}); got.Status != "matched" || len(got.Items) != 1 || got.Items[0].LotID != numbered.ID {
		t.Fatalf("numeric product label should remain searchable: %+v", got)
	}
	for _, query := range []string{"энергос 2 × 450 мл", "энергос 2 х 450 мл", "энергос 2 x 450 мл", "энергос 2×450 мл", "энергос 2Х0,45 л", "энергос 2X450ml", "энергос 2 * 450 мл", "энергос 2*450 мл"} {
		for _, tool := range []string{currentInventoryToolName, "resolve_current_stock", packageTool} {
			t.Run(tool+"/"+query, func(t *testing.T) {
				field := "query"
				if tool == currentInventoryToolName {
					field = "q"
				}
				expectMCPToolError(t, callMCPTool(t, client, tool, map[string]any{"query": query}), apiError{Code: "invalid_request", Field: field})
			})
		}
	}
}
