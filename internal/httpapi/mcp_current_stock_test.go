package httpapi

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestResolveCurrentStockThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const tool = "resolve_current_stock"
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const foreign = "other-account"
	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	addGrant := func(account string, scopes []string) mcpauth.GrantBinding {
		t.Helper()
		binding := mcpauth.GrantBinding{Issuer: issuer, Subject: account, ClientID: account + "-stock", Resource: resource}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
			issuer, binding.Subject, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, scopes); err != nil {
			t.Fatal(err)
		}
		return binding
	}
	for _, spec := range []struct {
		account string
		scopes  []string
	}{
		{owner, []string{mcpauth.ScopeRead, mcpauth.ScopeInventoryWrite}},
		{foreign, []string{mcpauth.ScopeInventoryWrite}},
	} {
		binding := addGrant(spec.account, spec.scopes)
		verifier[spec.account] = mcpauth.Principal{
			Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: spec.scopes,
		}
	}
	principal := verifier[owner]
	originalBinding := mcpauth.GrantBinding{Issuer: issuer, Subject: principal.Subject, ClientID: principal.ClientID, Resource: resource}
	principal.Scopes = []string{mcpauth.ScopeInventoryWrite}
	verifier["stock-only"] = principal
	principal.Scopes = []string{mcpauth.ScopeRead}
	verifier["meal-read-only"] = principal
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func(credential string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", credential)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	stock, meals, other := connect("stock-only"), connect("meal-read-only"), connect(foreign)
	both := connect(owner)
	stockTools, err := stock.ListTools(ctx, nil)
	if err != nil || len(stockTools.Tools) != 10 || !slices.ContainsFunc(stockTools.Tools, func(item *mcp.Tool) bool {
		return item.Name == tool && item.Annotations != nil && item.Annotations.ReadOnlyHint
	}) {
		t.Fatalf("inventory-only discovery = %+v, %v", stockTools, err)
	}
	args := map[string]any{"query": "йогурт"}
	expectMCPToolUnavailable(t, meals, tool, args)
	expectMCPToolError(t, callMCPTool(t, stock, tool, map[string]any{"query": "180 г"}), apiError{Code: "invalid_request", Field: "query"})

	product := func(account, name, brand, variant string, size int64, unit string) nutrition.Product {
		t.Helper()
		item, err := store.CreateProductCard(ctx, account, nutrition.CreateProduct{Name: name, Identity: &nutrition.ProductIdentity{
			Variant: &nutrition.ProductVariant{Brand: brand, Name: variant, PackageQuantityMilli: size, PackageUnit: unit},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	purchasedAt := time.Now().Add(-48 * time.Hour)
	receipts := 0
	receipt := func(name string, identity *nutrition.ProductIdentity) nutrition.Receipt {
		t.Helper()
		receipts++
		row, created, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: strconv.Itoa(receipts), FP: "3"},
			PurchasedAt:    purchasedAt,
			Items:          []nutrition.ReceiptItem{{Name: name, Identity: identity, QuantityMilli: 1000, QuantityUnit: "piece"}},
		})
		if err != nil || !created {
			t.Fatalf("receipt not created: %+v, %v", row, err)
		}
		return row
	}
	receive := func(row nutrition.Receipt) nutrition.StockLot {
		t.Helper()
		lot, created, err := store.ReceiveStockLot(ctx, owner, nutrition.ReceiveStockLot{ReceiptID: row.ID, ItemPosition: 1})
		if err != nil || !created {
			t.Fatalf("receipt lot not created: %+v, %v", lot, err)
		}
		return lot
	}
	t.Run("closed receipt pack", func(t *testing.T) {
		item := product(owner, "Халва тестовая", "Пример", "Ваниль", 180000, "g")
		row, _, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "2", FD: "42", FP: "8"}, PurchasedAt: purchasedAt,
			Items: []nutrition.ReceiptItem{{Name: item.Name, Identity: item.Identity, QuantityMilli: 2000, QuantityUnit: "piece"}}})
		if err != nil {
			t.Fatal(err)
		}
		lot := receive(row)
		closeArgs := map[string]any{"lot_id": lot.ID, "confirmed": true, "idempotency_key": "close-test-pack"}
		closed := decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, stock, finishStockLotTool, closeArgs))
		if closed.LotID != lot.ID {
			t.Fatal(closed)
		}
		lookup := func(args map[string]any) packageResult {
			return decodeStockMealTool[packageResult](t, callMCPTool(t, stock, packageTool, args))
		}
		unknown := receive(receipt("Конфета без фасовки", nil))
		if u := lookup(map[string]any{"lot_id": unknown.ID, "fraction": packageFraction{1, 3}}); u.PortionGrams != 0 || u.Lot == nil || u.Lot.PackageSource != "unknown" {
			t.Fatal(u)
		}
		snapshot := func() nutrition.SyncSnapshot {
			v, err := store.Snapshot(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		before := snapshot()
		rest := NewHandler(store, testSessions{account: owner})
		expectStockBalance(t, rest, lot.ID, 0)
		fresh := connect("stock-only")
		search := func(query string) packageResult {
			t.Helper()
			return decodeStockMealTool[packageResult](t, callMCPTool(t, fresh, packageTool, map[string]any{"query": query}))
		}
		history := search("Халва")
		if len(history.ReceiptLots) != 1 || history.ReceiptLots[0].LotID != lot.ID || history.ReceiptLots[0].ReceiptID != row.ID || history.PortionGrams != 0 || history.LotsHasMore {
			t.Fatal(history)
		}
		if u := search("Конфета"); len(u.ReceiptLots) != 1 || u.ReceiptLots[0].LotID != unknown.ID {
			t.Fatal(u)
		}
		if foreign := decodeStockMealTool[packageResult](t, callMCPTool(t, other, packageTool, map[string]any{"query": "Халва"})); len(foreign.ReceiptLots) != 0 || len(foreign.Candidates) != 0 {
			t.Fatal(foreign)
		}
		expectMCPToolError(t, callMCPTool(t, fresh, packageTool, map[string]any{"query": "Халва", "fraction": packageFraction{1, 3}}), apiError{Code: "invalid_request", Field: "fraction"})
		q := map[string]any{"lot_id": history.ReceiptLots[0].LotID}
		if lookup(q).PortionGrams != 0 {
			t.Fatal("guessed portion")
		}
		q["fraction"] = map[string]any{"numerator": 1, "denominator": 3}
		if r := lookup(q); r.PortionGrams != 60 || r.Lot == nil || r.Lot.LotID != lot.ID || r.Lot.ReceiptID != row.ID || r.Lot.QuantityMilli != 2000 || r.Lot.PackageSource != "receipt_line" || !reflect.DeepEqual(r, lookup(q)) {
			t.Fatalf("expected 60 g: %+v", r)
		}
		expectMCPToolUnavailable(t, meals, packageTool, q)
		expectMCPToolError(t, callMCPTool(t, other, packageTool, q), apiError{Code: "stock_lot_not_found"})
		q["fraction"] = map[string]any{"numerator": 1, "denominator": 0}
		expectMCPToolError(t, callMCPTool(t, stock, packageTool, q), apiError{Code: "invalid_request", Field: "fraction"})
		if !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("lookup changed snapshot")
		}
		expectStockBalance(t, rest, lot.ID, 0)
		second := product(owner, "Халва другая", "Пример", "Ваниль", 200000, "g")
		closeReceipt := func(card nutrition.Product) string {
			t.Helper()
			l := receive(receipt(card.Name, card.Identity))
			result := decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, stock, finishStockLotTool, map[string]any{"lot_id": l.ID, "confirmed": true, "idempotency_key": "close-" + l.ID}))
			return result.LotID
		}
		otherSize := closeReceipt(second)
		duplicate := closeReceipt(item)
		if h := search("Халва 200 г"); len(h.ReceiptLots) != 1 || h.ReceiptLots[0].LotID != otherSize {
			t.Fatal(h)
		}
		same := search("Халва 180 г")
		if len(same.Candidates) != 1 || len(same.ReceiptLots) != 2 || same.LotsHasMore || same.ReceiptLots[0].LotID == same.ReceiptLots[1].LotID {
			t.Fatal(same)
		}
		for _, ref := range same.ReceiptLots {
			if ref.LotID != lot.ID && ref.LotID != duplicate {
				t.Fatal(ref)
			}
		}
		if h := lookup(map[string]any{"query": "Халва"}); len(h.Candidates) != 2 || len(h.ReceiptLots) != 3 || h.PortionGrams != 0 {
			t.Fatal(h)
		}
		for range 4 {
			closeReceipt(item)
		}
		limited := search("Халва 180 г")
		if len(limited.ReceiptLots) != 5 || !limited.LotsHasMore || limited.HasMore || !reflect.DeepEqual(limited, search("Халва 180 г")) {
			t.Fatal(limited)
		}
		if r := decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, stock, tool, map[string]any{"query": "Халва"})); r.Status != "history_only" {
			t.Fatal(r)
		}
	})
	manual := func(account, operation string, item nutrition.Product, unit string, purchased time.Time) nutrition.StockLot {
		t.Helper()
		lot, created, err := store.ReceiveManualStockLot(ctx, account, operation, nutrition.CreateManualStockLot{
			ProductID: item.ID, PurchasedAt: purchased, QuantityMilli: 1000, QuantityUnit: unit,
		})
		if err != nil || !created {
			t.Fatalf("manual lot not created: %+v, %v", lot, err)
		}
		return lot
	}
	count := func(name, unit string, quantity int64, when time.Time) nutrition.StockCount {
		t.Helper()
		row, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
			Name: name, QuantityUnit: unit, QuantityMilli: &quantity, CountedAt: when,
		})
		if err != nil || !created {
			t.Fatalf("physical count not created: %+v, %v", row, err)
		}
		return row
	}
	resolve := func(client *mcp.ClientSession, query, status string) nutrition.CurrentStockResolution {
		t.Helper()
		call := callMCPTool(t, client, tool, map[string]any{"query": query})
		if call.IsError {
			t.Fatalf("%q failed: %+v", query, call)
		}
		encoded, err := json.Marshal(call.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var result nutrition.CurrentStockResolution
		if err := json.Unmarshal(encoded, &result); err != nil || result.Status != status ||
			result.Candidates == nil || result.CountObservations == nil {
			t.Fatalf("%q expected %s and explicit arrays, got %s: %v", query, status, encoded, err)
		}
		return result
	}

	north := product(owner, "Йогурт Север", "Север", "Йогурт", 180_000, "g")
	south := product(owner, "Йогурт Юг", "Юг", "Йогурт", 300_000, "g")
	external := product(foreign, "Йогурт Север", "Север", "Йогурт", 180_000, "g")
	first := receive(receipt(north.Name, north.Identity))
	second := manual(owner, "north-manual", north, "piece", purchasedAt)
	southLot := manual(owner, "south-manual", south, "piece", purchasedAt)
	externalLot := manual(foreign, "external", external, "piece", purchasedAt)
	receive(receipt("Йогурт Север, старая строка", nil))
	receipt("Тестовый хлеб без партии", nil)
	result := resolve(stock, "йогурт", "ambiguous")
	if len(result.Candidates) != 2 || !result.NeedsCheck || !result.HasPurchaseHistory {
		t.Fatalf("want two known cards and separate unknown evidence: %+v", result)
	}
	for _, tc := range []struct{ query, productID string }{
		{"йогурт 300 г", south.ID},
		{"йогурт 300 г?", south.ID},
		{"йогурт 180 г!", north.ID},
	} {
		result := resolve(stock, tc.query, "matched")
		if len(result.Candidates) != 1 || result.Candidates[0].ProductID != tc.productID {
			t.Fatalf("%q: %+v; want only %s", tc.query, result, tc.productID)
		}
	}
	resolve(stock, "йогурт 250 г?", "no_match")
	expectMCPToolError(t, callMCPTool(t, stock, tool, map[string]any{"query": "йогурт -300 г?"}), apiError{Code: "invalid_request", Field: "query"})
	countWithPunctuation := count("Йогурт 300 г?", "piece", 1000, time.Now())
	result = resolve(stock, "йогурт 300 г?", "matched")
	if len(result.Candidates) != 1 || result.Candidates[0].ProductID != south.ID ||
		len(result.Candidates[0].Lots) != 1 || result.Candidates[0].Lots[0].LotID != southLot.ID ||
		len(result.CountObservations) != 1 || result.CountObservations[0].CountID != countWithPunctuation.ID {
		t.Fatalf("saved count wording should remain separate from the matched lot: %+v", result)
	}
	result = resolve(stock, "мой обычный йогурт север", "matched")
	if !result.NeedsCheck || len(result.Candidates) != 1 || result.Candidates[0].ProductID != north.ID {
		t.Fatalf("unknown lot obscured the confirmed product: %+v", result)
	}
	candidate := result.Candidates[0]
	if candidate.Variant == nil || candidate.Variant.PackageQuantityMilli != "180000" ||
		len(candidate.Lots) != 2 || !slices.Contains(candidate.Lots, nutrition.CurrentStockLot{LotID: first.ID, QuantityMilli: "1000", QuantityUnit: "piece", ExpiryStatus: "unknown"}) ||
		!slices.Contains(candidate.Lots, nutrition.CurrentStockLot{LotID: second.ID, QuantityMilli: "1000", QuantityUnit: "piece", ExpiryStatus: "unknown"}) {
		t.Fatalf("one card should group both source types: %+v", candidate)
	}
	result = resolve(other, "йогурт", "matched")
	if len(result.Candidates) != 1 || result.Candidates[0].ProductID != external.ID ||
		!reflect.DeepEqual(result.Candidates[0].Lots, []nutrition.CurrentStockLot{{LotID: externalLot.ID, QuantityMilli: "1000", QuantityUnit: "piece", ExpiryStatus: "unknown"}}) {
		t.Fatalf("wrong account evidence: %+v", result)
	}
	resolve(stock, "тестовый хлеб", "history_only")
	resolve(stock, "несуществующий товар", "no_match")

	count("Груши без партии", "piece", 2000, purchasedAt)
	latest := count("Груши без партии", "piece", math.MaxInt64, time.Now())
	result = resolve(stock, "груши", "counted_only")
	if len(result.Candidates) != 0 || !reflect.DeepEqual(result.CountObservations, []nutrition.CurrentStockCount{{
		CountID: latest.ID, Name: latest.Name, QuantityMilli: "9223372036854775807", QuantityUnit: "piece", CountedAt: latest.CountedAt,
	}}) {
		t.Fatalf("count should be dated and unassigned: %+v", result)
	}
	count("Йогурт Север 300 г", "piece", 3000, time.Now())
	result = resolve(stock, "йогурт север 180 г", "matched")
	if len(result.Candidates) != 1 || len(result.Candidates[0].Lots) != 2 || len(result.CountObservations) != 0 {
		t.Fatalf("incompatible package is not evidence for the narrow query: %+v", result)
	}

	broad := count("Йогурт", "piece", 1000, time.Now())
	result = resolve(stock, "йогурт север 180 г", "needs_check")
	if len(result.Candidates) != 0 || len(result.CountObservations) != 1 || result.CountObservations[0].Name != broad.Name {
		t.Fatalf("narrow query bypassed a possible broad count: %+v", result)
	}
	fresh := manual(owner, "north-fresh", north, "piece", broad.CountedAt.Add(time.Microsecond))
	result = resolve(stock, "йогурт север 180 г", "matched")
	if !result.NeedsCheck || len(result.Candidates) != 1 ||
		!reflect.DeepEqual(result.Candidates[0].Lots, []nutrition.CurrentStockLot{{LotID: fresh.ID, QuantityMilli: "1000", QuantityUnit: "piece", ExpiryStatus: "unknown"}}) {
		t.Fatalf("only the provably fresh lot should be actionable: %+v", result)
	}
	count(south.Name, "piece", 0, time.Now())
	result = resolve(stock, "йогурт юг 300 г", "counted_only")
	if len(result.Candidates) != 0 {
		t.Fatalf("exact physical count should supersede the old lot: %+v", result)
	}
	juice := product(owner, "Яблочный сок", "Рассвет", "Яблочный сок", 750_000, "ml")
	manual(owner, "juice", juice, "ml", purchasedAt)
	count(juice.Name, "piece", 1000, time.Now())
	result = resolve(stock, juice.Name, "needs_check")
	if len(result.Candidates) != 0 || !result.NeedsCheck {
		t.Fatalf("name overlap across the two units needs confirmation: %+v", result)
	}
	pudding := product(owner, "Тестовый пудинг", "Север", "Пудинг", 100_000, "g")
	puddingLot := manual(owner, "pudding", pudding, "piece", purchasedAt)
	resolve(stock, pudding.Name, "matched")
	if _, _, err := store.AdjustStockLot(ctx, owner, "deplete-pudding", puddingLot.ID,
		nutrition.AdjustStockLot{QuantityMilli: 1000, QuantityUnit: "piece"}); err != nil {
		t.Fatal(err)
	}
	result = resolve(stock, pudding.Name, "history_only")
	if len(result.Candidates) != 0 {
		t.Fatalf("depleted lot should be available only in the history: %+v", result)
	}
	if got, err := store.StockLot(ctx, owner, first.ID); err != nil || got.RemainingQuantityMilli != 1000 {
		t.Fatalf("read-only search changed the original lot: %+v, %v", got, err)
	}

	const setExpiry = "set_stock_lot_expiry"
	kefir := product(owner, "Тестовый кефир", "Север", "Кефир", 180_000, "g")
	expiredLot := manual(owner, "kefir-first", kefir, "piece", purchasedAt)
	undatedLot := manual(owner, "kefir-second", kefir, "piece", purchasedAt)
	expiredArgs := map[string]any{"lot_id": expiredLot.ID, "expires_on": "2000-02-29", "expected_expires_on": nil}
	expectMCPToolUnavailable(t, meals, setExpiry, expiredArgs)
	expectMCPToolError(t, callMCPTool(t, other, setExpiry, expiredArgs), apiError{Code: "stock_lot_not_found"})
	reply := callMCPTool(t, stock, setExpiry, expiredArgs)
	if updated := decodeStockMealTool[stockLotExpiryResult](t, reply); updated.LotID != expiredLot.ID ||
		updated.ExpiresOn == nil || *updated.ExpiresOn != "2000-02-29" {
		t.Fatalf("expiry receipt = %+v", updated)
	}
	if replay := callMCPTool(t, stock, setExpiry, expiredArgs); !reflect.DeepEqual(replay.StructuredContent, reply.StructuredContent) {
		t.Fatalf("expiry retry changed its result: %+v", replay)
	}
	wrong := copyMCPArguments(expiredArgs)
	wrong["expires_on"] = "2026-02-29"
	expectMCPToolError(t, callMCPTool(t, stock, setExpiry, wrong), apiError{Code: "invalid_request", Field: "expires_on"})
	wrong["expires_on"] = "2099-12-30"
	expectMCPToolError(t, callMCPTool(t, stock, setExpiry, wrong), apiError{Code: "stock_lot_expiry_conflict"})
	result = resolve(stock, kefir.Name, "matched")
	if len(result.Candidates) != 1 || !reflect.DeepEqual(result.Candidates[0].Lots, []nutrition.CurrentStockLot{{
		LotID: undatedLot.ID, QuantityMilli: "1000", QuantityUnit: "piece", ExpiryStatus: "unknown",
	}}) || len(result.ExpiryChecks) != 1 || result.ExpiryChecks[0].LotID != expiredLot.ID ||
		result.ExpiryChecks[0].ExpiryStatus != "expired" || result.ExpiryAsOf == "" {
		t.Fatalf("availability should distinguish two lots of the same product: %+v", result)
	}
	rest := NewHandler(store, testSessions{account: owner})
	expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(kefir.Name, "piece"), "", ""),
		"calculated", new(int64(2000)), new(int64(2000)), new(int64(1000)), nil)
	lotPath := lotsPath + "/" + expiredLot.ID
	expectStockError(t, request(rest, http.MethodPut, lotPath+"/expiry", "", `{"expires_on":null}`),
		http.StatusBadRequest, "invalid_request", "expected_expires_on")
	restUpdate := decode[nutrition.StockLot](t, request(rest, http.MethodPut, lotPath+"/expiry", "",
		`{"expires_on":"2099-12-30","expected_expires_on":"2000-02-29"}`), http.StatusOK)
	if restUpdate.ExpiresOn == nil || *restUpdate.ExpiresOn != "2099-12-30" || restUpdate.RemainingQuantityMilli != 1000 ||
		!restUpdate.ReceivedAt.Equal(expiredLot.ReceivedAt) {
		t.Fatalf("REST corrected expiry and should preserve quantity and time: %+v", restUpdate)
	}
	result = resolve(stock, kefir.Name, "matched")
	if len(result.Candidates) != 1 || len(result.Candidates[0].Lots) != 2 || len(result.ExpiryChecks) != 0 ||
		!slices.ContainsFunc(result.Candidates[0].Lots, func(lot nutrition.CurrentStockLot) bool {
			return lot.LotID == expiredLot.ID && lot.ExpiryStatus == "future"
		}) {
		t.Fatalf("corrected lot should be available again: %+v", result)
	}
	expectMCPToolError(t, callMCPTool(t, stock, setExpiry, expiredArgs), apiError{Code: "stock_lot_expiry_conflict"})

	{
		const group = "Тестовая крупа"
		pack := &nutrition.ProductVariant{Brand: "Вымышленная марка", Name: "Крупа золотистая", PackageQuantityMilli: 450_000, PackageUnit: "g"}
		arrivalAt := time.Now().Add(-30 * time.Minute)
		checkedAt := arrivalAt.Add(-time.Hour)
		old := product(owner, group+" янтарная", pack.Brand, "Крупа янтарная", 400_000, "g")
		oldLot := manual(owner, "older-synthetic-grain", old, "piece", checkedAt.Add(-time.Hour))
		if _, err := pool.Exec(ctx, "UPDATE inventory_lots SET received_at=$1 WHERE id=$2", checkedAt.Add(-time.Hour), oldLot.ID); err != nil {
			t.Fatal(err)
		}
		input := nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "77", FD: "1", FP: "3"},
			PurchasedAt:    arrivalAt,
			Items: []nutrition.ReceiptItem{
				{Name: "Тестовая морковь весовая", QuantityMilli: 723_000, QuantityUnit: "g"},
				{Name: group + " золотистая", QuantityMilli: 2000, QuantityUnit: "piece", Identity: &nutrition.ProductIdentity{Variant: pack}},
				{Name: "Тестовые томаты в банке", QuantityMilli: 4000, QuantityUnit: "piece"},
				{Name: "Тестовый заказ хлеба", QuantityMilli: 1000, QuantityUnit: "piece"},
			},
		}
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		check := decode[nutrition.Receipt](t, request(rest, http.MethodPost, "/v1/receipts", "", string(body)), http.StatusCreated)
		if check.Items[1].ProductID != nil || !reflect.DeepEqual(check.Items[1].Identity.Variant, pack) {
			t.Fatalf("receipt did not retain the unlinked variant: %+v", check.Items[1])
		}
		resolve(stock, group+" золотистая", "history_only")
		count(old.Name, "piece", 1000, checkedAt.Add(-time.Minute))
		count(group, "piece", 0, checkedAt)
		groupReply := callMCPTool(t, stock, tool, map[string]any{"query": group})
		var sawReceiptName bool
		for _, content := range groupReply.Content {
			if body, ok := content.(*mcp.TextContent); ok && strings.Contains(body.Text, "Original matching receipt names") {
				sawReceiptName = strings.Contains(body.Text, check.Items[1].Name) && !strings.Contains(body.Text, old.Name)
			}
		}
		if !sawReceiptName {
			t.Fatalf("group count omitted the original receipt variant: %+v", groupReply.Content)
		}
		expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(old.Name, "piece"), "", ""),
			"empty", new(int64(0)), new(int64(0)), nil, nil)
		older := resolve(stock, old.Name, "counted_only")
		if len(older.Candidates) != 0 || len(older.CountObservations) != 1 || older.CountObservations[0].QuantityMilli != "0" {
			t.Fatalf("old lot appeared after the count: %+v", older)
		}
		report := decodeStockMealTool[nutrition.StockBalanceExplanation](t, callMCPTool(t, stock,
			"explain_current_stock", map[string]any{"name": old.Name, "quantity_unit": "piece"}))
		if report.Status != "empty" || report.RecipeAvailableMilli != nil {
			t.Fatalf("MCP balance offered old stock: %+v", report)
		}
		for position, item := range input.Items[:3] {
			receiveBody := stockReceiptBody(check.ID, position+1)
			lot := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", receiveBody), http.StatusCreated)
			replay := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", receiveBody), http.StatusOK)
			if replay.ID != lot.ID || replay.RemainingQuantityMilli != item.QuantityMilli {
				t.Fatalf("receipt replay changed stock: first=%+v replay=%+v", lot, replay)
			}
			balance := decode[nutrition.CurrentInventory](t,
				request(rest, http.MethodGet, currentInventoryPath(item.Name, item.QuantityUnit), "", ""), http.StatusOK)
			quantity := &item.QuantityMilli
			if balance.Status != "calculated" || balance.QuantityUnit != item.QuantityUnit ||
				!reflect.DeepEqual(balance.MinQuantityMilli, quantity) ||
				!reflect.DeepEqual(balance.MaxQuantityMilli, quantity) ||
				!reflect.DeepEqual(balance.RecipeAvailableMilli, quantity) {
				t.Fatalf("fresh receipt was not available: %+v", balance)
			}
			reply := callMCPTool(t, stock, tool, map[string]any{"query": item.Name})
			found := decodeStockMealTool[nutrition.CurrentStockResolution](t, reply)
			if len(found.Candidates) != 0 || !found.NeedsCheck || len(reply.Content) == 0 {
				t.Fatalf("expected known physical quantity separately from product candidates: %+v", reply)
			}
			receiptText, ok := reply.Content[0].(*mcp.TextContent)
			if !ok || !strings.Contains(receiptText.Text, item.Name) ||
				!strings.Contains(receiptText.Text, strconv.FormatInt(item.QuantityMilli, 10)+" "+item.QuantityUnit) ||
				position == 1 && !strings.Contains(receiptText.Text, "450000 g") {
				t.Fatalf("missing receipt evidence for %q: %+v", item.Name, reply.Content)
			}
			if _, _, err := store.AdjustStockLot(ctx, owner, "finish-receipt-line-"+strconv.Itoa(position), lot.ID,
				nutrition.AdjustStockLot{QuantityMilli: item.QuantityMilli, QuantityUnit: item.QuantityUnit}); err != nil {
				t.Fatal(err)
			}
			finished := callMCPTool(t, stock, tool, map[string]any{"query": item.Name})
			if decoded := decodeStockMealTool[nutrition.CurrentStockResolution](t, finished); len(decoded.Candidates) != 0 {
				t.Fatalf("empty lot appeared after depletion: %+v", decoded)
			}
			for _, content := range finished.Content {
				if body, ok := content.(*mcp.TextContent); ok && strings.Contains(body.Text, item.Name) {
					t.Fatalf("empty lot still appears in receipt stock: %s", body.Text)
				}
			}
		}
		resolve(stock, input.Items[3].Name, "history_only")
		expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(input.Items[3].Name, "piece"), "", ""),
			"unknown", nil, nil, nil, nil)
		if unchanged, err := store.StockLot(ctx, owner, oldLot.ID); err != nil || unchanged.RemainingQuantityMilli != 1000 {
			t.Fatalf("read-only projections changed the original lot: %+v, %v", unchanged, err)
		}
		const alias = "Чековая позиция Б5"
		aliased := receive(receipt(alias, old.Identity))
		if _, err := pool.Exec(ctx, "UPDATE inventory_lots SET received_at=$1 WHERE id=$2", checkedAt.Add(-time.Hour), aliased.ID); err != nil {
			t.Fatal(err)
		}
		count(alias, "piece", 1000, checkedAt.Add(-time.Minute))
		expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(alias, "piece"), "", ""),
			"empty", new(int64(0)), new(int64(0)), nil, nil)
		aliasStock := resolve(stock, alias, "counted_only")
		if len(aliasStock.Candidates) != 0 || len(aliasStock.CountObservations) != 1 ||
			aliasStock.CountObservations[0].Name != group {
			t.Fatalf("the receipt alias resurrected an older count or lot: %+v", aliasStock)
		}
		fresh := manual(owner, "fresh-synthetic-grain", old, "piece", arrivalAt)
		expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(old.Name, "piece"), "", ""),
			"calculated", new(int64(1000)), new(int64(1000)), new(int64(1000)), nil)
		late := manual(owner, "late-synthetic-grain", old, "piece", checkedAt.Add(-time.Hour))
		expectCurrentInventory(t, request(rest, http.MethodGet, currentInventoryPath(old.Name, "piece"), "", ""),
			"unknown", nil, nil, nil, nil)
		after := resolve(stock, old.Name, "matched")
		if len(after.Candidates) != 1 || len(after.Candidates[0].Lots) != 1 ||
			after.Candidates[0].Lots[0].LotID != fresh.ID || after.Candidates[0].Lots[0].LotID == late.ID {
			t.Fatalf("only the unambiguously fresh lot should be returned: %+v", after)
		}
	}

	if _, err := grants.Set(ctx, owner, originalBinding, []string{mcpauth.ScopeRead}); err != nil {
		t.Fatal(err)
	}
	narrowed, err := both.ListTools(ctx, nil)
	if err != nil || len(narrowed.Tools) != 4 || narrowed.Tools[0].Name != dailyProteinChangeTool ||
		narrowed.Tools[1].Name != wakeFoodDayToolName || narrowed.Tools[2].Name != "get_meal" || narrowed.Tools[3].Name != listMealsForDateTool {
		t.Fatalf("tools after scope withdrawal: %+v, %v", narrowed, err)
	}
	expectMCPToolUnavailable(t, both, tool, args)
	expectMCPToolUnavailable(t, both, setExpiry, expiredArgs)
	if err := grants.Revoke(ctx, owner, originalBinding); err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"resolve_current_stock","arguments":{"query":"йогурт"}}}`
	expectStatus(t, requestWithToken(handler, owner, http.MethodPost, resource, "", rpc), http.StatusUnauthorized)
}

func TestPackagePortionNoRounding(t *testing.T) {
	for _, unit := range []string{"g", "ml", "piece"} {
		c := nutrition.PurchasedProductCandidate{ReceiptVariant: &nutrition.ProductVariant{PackageQuantityMilli: 200000, PackageUnit: unit}}
		if exactPackageGrams(c, &packageFraction{1, 3}) != 0 || unit != "g" && exactPackageGrams(c, &packageFraction{1, 2}) != 0 {
			t.Fatal(unit)
		}
	}
}
