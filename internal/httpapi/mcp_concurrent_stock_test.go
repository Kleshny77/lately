package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestConcurrentComponentStockMealsThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{
		Issuer: issuer, Subject: owner, ClientID: "concurrent-client", Resource: resource,
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {
		Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes,
	}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	clients := make([]*mcp.ClientSession, 2)
	for i := range clients {
		clients[i], err = mealMCPClient(ctx, server.URL+"/mcp", "both")
		if err != nil {
			t.Fatal(err)
		}
		client := clients[i]
		t.Cleanup(func() { _ = client.Close() })
	}
	product, err := store.CreateProduct(ctx, owner, "Вымышленный продукт")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "race-buy", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: now.Add(-time.Hour), QuantityMilli: 100000, QuantityUnit: "g",
	})
	if err != nil || !created {
		t.Fatalf("seed lot: created=%t, err=%v", created, err)
	}
	args := make([]map[string]any, 2)
	for i := range args {
		args[i] = map[string]any{
			"idempotency_key": fmt.Sprintf("race-meal-%d", i),
			"date":            now.Format(time.DateOnly),
			"name":            fmt.Sprintf("Вымышленное блюдо %d", i),
			"grams":           100,
			"consumed_at":     now.Format(time.RFC3339Nano),
			"components": []map[string]any{
				{"name": "Продукт", "stock_debit": map[string]any{
					"lot_id": lot.ID, "quantity_milli": "100000", "quantity_unit": "g",
					"expected_remaining_milli": "100000",
				}},
				{"name": "Другой компонент"},
			},
		}
	}

	results := make([]*mcp.CallToolResult, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = clients[i].CallTool(ctx, &mcp.CallToolParams{
				Name: recordComponentStockMealTool, Arguments: args[i],
			})
		}(i)
	}
	close(start)
	wg.Wait()

	decoded := make([]mcpComponentStockMealResult, 2)
	counts := map[string]int{}
	for i := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		decoded[i] = decodeStockMealTool[mcpComponentStockMealResult](t, results[i])
		if decoded[i].Meal.ID == "" || len(decoded[i].Components) != 2 {
			t.Fatalf("unexpected result %d: %+v", i, decoded[i])
		}
		stock := decoded[i].Components[0]
		counts[stock.Status]++
		if stock.Status == "pending" && stock.Reason != "stock_needs_check" {
			t.Fatalf("unexpected pending reason: %+v", stock)
		}
		if decoded[i].Components[1].Status != "pending" || decoded[i].Components[1].Reason != "quantity_unknown" {
			t.Fatalf("unexpected second component: %+v", decoded[i].Components[1])
		}
	}
	if decoded[0].Meal.ID == decoded[1].Meal.ID || counts["completed"] != 1 || counts["pending"] != 1 {
		t.Fatalf("unexpected concurrent results: %+v, %+v", decoded[0], decoded[1])
	}
	for i := range clients {
		replay := decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, clients[i], recordComponentStockMealTool, args[i]))
		if !reflect.DeepEqual(replay, decoded[i]) {
			t.Fatalf("replay %d: %+v, want %+v", i, replay, decoded[i])
		}
	}
	rest := NewHandler(store, testSessions{account: owner})
	expectStockBalance(t, rest, lot.ID, 0)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 2 || snapshot.Cursor != 2 {
		t.Fatalf("expected two meals and two events: %+v", snapshot)
	}
}
