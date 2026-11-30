package httpapi

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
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
	if err != nil || len(stockTools.Tools) != 2 || !slices.ContainsFunc(stockTools.Tools, func(item *mcp.Tool) bool {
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
	manual(owner, "south-manual", south, "piece", purchasedAt)
	externalLot := manual(foreign, "external", external, "piece", purchasedAt)
	receive(receipt("Йогурт Север, старая строка", nil))
	receipt("Тестовый хлеб без партии", nil)
	result := resolve(stock, "йогурт", "ambiguous")
	if len(result.Candidates) != 2 || !result.NeedsCheck || !result.HasPurchaseHistory {
		t.Fatalf("want two known cards and separate unknown evidence: %+v", result)
	}
	result = resolve(stock, "мой обычный йогурт север", "matched")
	if !result.NeedsCheck || len(result.Candidates) != 1 || result.Candidates[0].ProductID != north.ID {
		t.Fatalf("unknown lot obscured the confirmed product: %+v", result)
	}
	candidate := result.Candidates[0]
	if candidate.Variant == nil || candidate.Variant.PackageQuantityMilli != "180000" ||
		len(candidate.Lots) != 2 || !slices.Contains(candidate.Lots, nutrition.CurrentStockLot{LotID: first.ID, QuantityMilli: "1000", QuantityUnit: "piece"}) ||
		!slices.Contains(candidate.Lots, nutrition.CurrentStockLot{LotID: second.ID, QuantityMilli: "1000", QuantityUnit: "piece"}) {
		t.Fatalf("one card should group both source types: %+v", candidate)
	}
	result = resolve(other, "йогурт", "matched")
	if len(result.Candidates) != 1 || result.Candidates[0].ProductID != external.ID ||
		!reflect.DeepEqual(result.Candidates[0].Lots, []nutrition.CurrentStockLot{{LotID: externalLot.ID, QuantityMilli: "1000", QuantityUnit: "piece"}}) {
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
		!reflect.DeepEqual(result.Candidates[0].Lots, []nutrition.CurrentStockLot{{LotID: fresh.ID, QuantityMilli: "1000", QuantityUnit: "piece"}}) {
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

	if _, err := grants.Set(ctx, owner, originalBinding, []string{mcpauth.ScopeRead}); err != nil {
		t.Fatal(err)
	}
	narrowed, err := both.ListTools(ctx, nil)
	if err != nil || len(narrowed.Tools) != 1 || narrowed.Tools[0].Name != "get_meal" {
		t.Fatalf("tools after scope withdrawal: %+v, %v", narrowed, err)
	}
	expectMCPToolUnavailable(t, both, tool, args)
	if err := grants.Revoke(ctx, owner, originalBinding); err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"resolve_current_stock","arguments":{"query":"йогурт"}}}`
	expectStatus(t, requestWithToken(handler, owner, http.MethodPost, resource, "", rpc), http.StatusUnauthorized)
}
