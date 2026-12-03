package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestExplainCurrentStockThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		tool     = "explain_current_stock"
		resource = "https://mcp.example.test/mcp"
		issuer   = "https://auth.example.test/realms/pilot"
		foreign  = "other-account"
		name     = "Йогурт Север"
		unit     = "piece"
		mealName = "Private meal fixture"
	)
	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	addGrant := func(account string, scopes []string) mcpauth.GrantBinding {
		t.Helper()
		binding := mcpauth.GrantBinding{Issuer: issuer, Subject: account, ClientID: account + "-explain-stock", Resource: resource}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, scopes); err != nil {
			t.Fatal(err)
		}
		verifier[account] = mcpauth.Principal{
			Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeInventoryWrite},
		}
		return binding
	}
	binding := addGrant(owner, []string{mcpauth.ScopeRead, mcpauth.ScopeInventoryWrite})
	addGrant(foreign, []string{mcpauth.ScopeInventoryWrite})
	mealsToken := verifier[owner]
	mealsToken.Scopes = []string{mcpauth.ScopeRead}
	verifier["meals-only"] = mealsToken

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
	stock := connect(owner)
	other := connect(foreign)
	args := map[string]any{"name": "  йОГУРТ   СЕВЕР ", "quantity_unit": unit}
	tools, err := stock.ListTools(ctx, nil)
	if err != nil || !slices.ContainsFunc(tools.Tools, func(available *mcp.Tool) bool {
		return available.Name == tool && available.Annotations != nil && available.Annotations.ReadOnlyHint
	}) {
		t.Fatalf("expected a read-only stock tool: %+v, %v", tools, err)
	}
	expectMCPToolUnavailable(t, connect("meals-only"), tool, args)

	product, err := store.CreateProduct(ctx, owner, name)
	if err != nil {
		t.Fatal(err)
	}
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "yogurt-explanation-lot", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Now().Add(-2 * time.Hour), QuantityMilli: 5000, QuantityUnit: unit,
	})
	if err != nil || !created {
		t.Fatalf("could not create fixture lot: %+v, %v", lot, err)
	}
	observe := func(account string, quantity int64) nutrition.StockCount {
		t.Helper()
		count, created, err := store.CreateStockCount(ctx, account, nutrition.CreateStockCount{
			Name: name, QuantityUnit: unit, QuantityMilli: &quantity, CountedAt: lot.ReceivedAt,
		})
		if err != nil || !created {
			t.Fatalf("could not create fixture count: %+v, %v", count, err)
		}
		return count
	}
	count := observe(owner, 3000)
	foreignCount := observe(foreign, 9_007_199_254_740_993)

	createMeal := func(key string, pendingReason *string) nutrition.Meal {
		t.Helper()
		meal, err := store.Create(ctx, owner, key, nutrition.CreateMeal{
			Name: mealName, Date: count.CountedAt.Format(time.DateOnly), Grams: 180, StockDebitPendingReason: pendingReason,
		})
		if err != nil {
			t.Fatal(err)
		}
		return meal
	}
	refineMeal := func(meal nutrition.Meal, key string, consumedAt *time.Time, wantStatus string) nutrition.Meal {
		t.Helper()
		result, err := store.RefineStockMeal(ctx, owner, key, meal.ID, nutrition.RefineStockMeal{
			Revision: meal.Revision, ProductID: product.ID, ConsumedAt: consumedAt,
			StockDebit: &nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: unit},
		})
		if err != nil || result.StockDebit.Status != wantStatus {
			t.Fatalf("want %s stock debit, got %+v: %v", wantStatus, result.StockDebit, err)
		}
		return result.Meal
	}
	beforeTime := count.CountedAt.Add(-time.Hour)
	afterTime := count.CountedAt.Add(time.Microsecond)
	before := refineMeal(createMeal("before", nil), "debit-before", &beforeTime, "completed")
	after := refineMeal(createMeal("after", nil), "debit-after", &afterTime, "completed")
	pending := refineMeal(createMeal("pending", nil), "debit-pending", nil, "pending")
	deleted := refineMeal(createMeal("deleted", nil), "debit-deleted", nil, "pending")
	if err := store.Delete(ctx, owner, "delete-pending-meal", deleted.ID, deleted.Revision); err != nil {
		t.Fatal(err)
	}
	unassigned := createMeal("unassigned-pending", new("lot_unknown"))

	type movement struct {
		Kind          string `json:"kind"`
		MinDeltaMilli string `json:"min_delta_milli"`
		MaxDeltaMilli string `json:"max_delta_milli"`
	}
	type explanation struct {
		Status               string                       `json:"status"`
		QuantityUnit         string                       `json:"quantity_unit"`
		MinQuantityMilli     *string                      `json:"min_quantity_milli"`
		MaxQuantityMilli     *string                      `json:"max_quantity_milli"`
		RecipeAvailableMilli *string                      `json:"recipe_available_milli"`
		LastCount            *nutrition.CurrentStockCount `json:"last_count"`
		Movements            []movement                   `json:"movements"`
		PendingTimingCount   int64                        `json:"pending_timing_count"`
	}
	explain := func(client *mcp.ClientSession, arguments map[string]any) explanation {
		t.Helper()
		result := callMCPTool(t, client, tool, arguments)
		wire, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{mealName, before.ID, after.ID, pending.ID, deleted.ID, unassigned.ID} {
			if strings.Contains(string(wire), private) {
				t.Fatalf("inventory-only MCP exposed meal details: %s", wire)
			}
		}
		return decodeStockMealTool[explanation](t, result)
	}

	lastCount := nutrition.StockCountObservation(count)
	want := explanation{
		Status: "calculated", QuantityUnit: unit, MinQuantityMilli: new("2000"), MaxQuantityMilli: new("2000"),
		RecipeAvailableMilli: new("2000"), LastCount: &lastCount, PendingTimingCount: 1,
		Movements: []movement{{Kind: "meal_debit", MinDeltaMilli: "-1000", MaxDeltaMilli: "-1000"}},
	}
	if got := explain(stock, args); !reflect.DeepEqual(got, want) {
		t.Fatalf("want only one debit after the baseline and one attributed pending item: %#v, want %#v", got, want)
	}
	if otherUnit := explain(stock, map[string]any{"name": name, "quantity_unit": "g"}); otherUnit.Status != "unknown" ||
		otherUnit.LastCount != nil || otherUnit.MinQuantityMilli != nil || otherUnit.MaxQuantityMilli != nil ||
		otherUnit.PendingTimingCount != 0 || len(otherUnit.Movements) != 0 {
		t.Fatalf("wrong unit received piece evidence: %+v", otherUnit)
	}
	if isolated := explain(other, args); isolated.LastCount == nil || isolated.LastCount.CountID != foreignCount.ID ||
		isolated.MinQuantityMilli == nil || *isolated.MinQuantityMilli != "9007199254740993" || isolated.PendingTimingCount != 0 ||
		len(isolated.Movements) != 0 {
		t.Fatalf("another account received the owner's movements or pending items: %+v", isolated)
	}

	refineMeal(pending, "resolve-pending-as-before", &beforeTime, "completed")
	want.PendingTimingCount = 0
	if got := explain(stock, args); !reflect.DeepEqual(got, want) {
		t.Fatalf("the resolved debit before the count affected the result: %#v, want %#v", got, want)
	}

	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, stock, tool, args)
}
