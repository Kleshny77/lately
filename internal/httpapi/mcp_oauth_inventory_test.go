package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestManualPurchaseThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const tool = "record_manual_purchase"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: "inventory-owner", ClientID: "inventory-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`, issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	allScopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, allScopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{}
	for _, entry := range []struct {
		token  string
		scopes []string
	}{
		{"all", allScopes},
		{"meals", []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}},
		{"read", []string{mcpauth.ScopeRead}},
		{"write", []string{mcpauth.ScopeWrite}},
		{"inventory", []string{mcpauth.ScopeInventoryWrite}},
		{"read-inventory", []string{mcpauth.ScopeRead, mcpauth.ScopeInventoryWrite}},
		{"write-inventory", []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}},
	} {
		verifier[entry.token] = mcpauth.Principal{Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: entry.scopes}
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	clients := map[string]*mcp.ClientSession{}
	for credential, principal := range verifier {
		client, err := mealMCPClient(ctx, server.URL+"/mcp", credential)
		if err != nil {
			t.Fatal(err)
		}
		clients[credential] = client
		t.Cleanup(func() { _ = client.Close() })
		tools, err := client.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, item := range tools.Tools {
			names = append(names, item.Name)
		}
		want := []string{}
		if slices.Contains(principal.Scopes, mcpauth.ScopeRead) {
			want = append(want, dailyProteinChangeTool, "get_meal", listMealsForDateTool, wakeFoodDayToolName)
		}
		if slices.Contains(principal.Scopes, mcpauth.ScopeWrite) {
			want = append(want, "correct_meal_portion", recordPieceMealTool)
		}
		if slices.Contains(principal.Scopes, mcpauth.ScopeRead) && slices.Contains(principal.Scopes, mcpauth.ScopeWrite) {
			want = append(want, repeatMealTool)
		}
		if slices.Contains(principal.Scopes, mcpauth.ScopeInventoryWrite) {
			want = append(want, tool, recordReceiptLabelTool, "explain_current_stock", packageTool, "resolve_current_stock", preparedBatchRepeatToolName, "set_stock_lot_expiry", openStockBundleTool, finishStockLotTool, currentInventoryToolName)
			if slices.Contains(principal.Scopes, mcpauth.ScopeWrite) {
				want = append(want, "check_stock_meal_recording", "complete_meal_stock_debit", "correct_prepared_meal_portion", correctMealTimeTool, "record_meal_items", "record_stock_meal", "refine_stock_meal", recordComponentStockMealTool, checkComponentStockMealTool)
			}
		}
		sort.Strings(names)
		sort.Strings(want)
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("token %s tools = %v, want %v", credential, names, want)
		}
	}

	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: "Синтетический йогурт", Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
		Brand: "Synthetic", Name: "Natural", PackageQuantityMilli: 250000, PackageUnit: "g",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.CreateProduct(ctx, "other-account", "Чужой товар")
	if err != nil {
		t.Fatal(err)
	}
	purchasedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	args := map[string]any{"idempotency_key": "manual-through-oauth", "product_id": product.ID,
		"purchased_at": purchasedAt.Format(time.RFC3339Nano), "quantity_milli": 2000, "quantity_unit": "piece"}
	for _, credential := range []string{"meals", "read", "write"} {
		expectMCPToolUnavailable(t, clients[credential], tool, args)
	}
	foreignArgs := copyMCPArguments(args)
	foreignArgs["product_id"], foreignArgs["idempotency_key"] = foreign.ID, "manual-foreign"
	expectMCPToolError(t, callMCPTool(t, clients["inventory"], tool, foreignArgs), apiError{Code: "product_not_found"})
	result := callMCPTool(t, clients["inventory"], tool, args)
	if result.IsError {
		t.Fatalf("manual purchase failed: %+v", result)
	}
	body, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var lot nutrition.StockLot
	if err := json.Unmarshal(body, &lot); err != nil {
		t.Fatal(err)
	}
	if lot.ReceivedQuantityMilli != 2000 || lot.RemainingQuantityMilli != 2000 || lot.ManualPurchase == nil || lot.ManualPurchase.ProductID != product.ID || !lot.ManualPurchase.PurchasedAt.Equal(purchasedAt) {
		t.Fatalf("unexpected manual lot: %+v", lot)
	}
	if _, err := store.StockLot(ctx, "other-account", lot.ID); !errors.Is(err, nutrition.ErrStockLotNotFound) {
		t.Fatalf("manual lot visible to another account: %v", err)
	}
	firstParty, err := accounts.NewDevVerifier("synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, firstParty, owner)
	session, err := sessions.Login(ctx, "synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	rest := NewHandler(store, sessions)
	payload := nutrition.CreateManualStockLot{ProductID: product.ID, PurchasedAt: purchasedAt, QuantityMilli: 2000, QuantityUnit: "piece"}
	restBody, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	retry := requestWithToken(rest, session.AccessToken, http.MethodPost, "/v1/inventory/lots/manual", args["idempotency_key"].(string), string(restBody))
	want := decode[map[string]any](t, retry, http.StatusOK)
	if !reflect.DeepEqual(result.StructuredContent, want) {
		t.Fatalf("REST replay changed manual lot: MCP %+v REST %+v", result.StructuredContent, want)
	}
	replayed := callMCPTool(t, clients["all"], tool, args)
	if replayed.IsError || !reflect.DeepEqual(replayed.StructuredContent, want) {
		t.Fatalf("MCP replay changed manual lot: %+v", replayed)
	}
	newCard := nutrition.CreateProduct{Name: "Другой синтетический йогурт", Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
		Brand: "Synthetic", Name: "Berry", PackageQuantityMilli: 180000, PackageUnit: "g",
	}}}
	restFirstInput := nutrition.CreateManualStockLot{Product: &newCard, PurchasedAt: purchasedAt, QuantityMilli: 1000, QuantityUnit: "piece"}
	restFirstBody, err := json.Marshal(restFirstInput)
	if err != nil {
		t.Fatal(err)
	}
	restFirst := decode[map[string]any](t, requestWithToken(rest, session.AccessToken, http.MethodPost,
		"/v1/inventory/lots/manual", "manual-rest-first", string(restFirstBody)), http.StatusCreated)
	mcpSecond := callMCPTool(t, clients["inventory"], tool, map[string]any{
		"idempotency_key": "manual-rest-first", "product": newCard, "purchased_at": purchasedAt.Format(time.RFC3339Nano),
		"quantity_milli": 1000, "quantity_unit": "piece",
	})
	if mcpSecond.IsError || !reflect.DeepEqual(mcpSecond.StructuredContent, restFirst) {
		t.Fatalf("MCP replay changed REST-first purchase: %+v / %+v", mcpSecond, restFirst)
	}
	var meals, lots int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM meals WHERE account_id=$1`, owner).Scan(&meals); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM inventory_lots WHERE account_id=$1`, owner).Scan(&lots); err != nil {
		t.Fatal(err)
	}
	if meals != 0 || lots != 2 {
		t.Fatalf("purchase produced %d meals and %d lots", meals, lots)
	}
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, clients["all"], tool, args)
	if _, err := grants.Set(ctx, owner, binding, allScopes); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("narrowed grant widened: %v", err)
	}
	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`
	req := httptest.NewRequest(http.MethodPost, resource, strings.NewReader(rpc))
	req.Header.Set("Authorization", "Bearer all")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized || !strings.Contains(response.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("revoked inventory grant got %d %q", response.Code, response.Body.String())
	}
}

func copyMCPArguments(args map[string]any) map[string]any {
	copy := make(map[string]any, len(args))
	for k, v := range args {
		copy[k] = v
	}
	return copy
}
