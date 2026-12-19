package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestStockBundleAndExplicitFinishThroughMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "bundle-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	now := time.Now().UTC()
	date := now.Format(time.DateOnly)
	newProduct := func(name string) nutrition.Product {
		t.Helper()
		p, err := store.CreateProduct(ctx, owner, name)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	lot := func(p nutrition.Product, key string, amount int64, unit string) nutrition.StockLot {
		t.Helper()
		result, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{
			ProductID: p.ID, PurchasedAt: now.Add(-time.Hour), QuantityMilli: amount, QuantityUnit: unit,
		})
		if err != nil || !created {
			t.Fatalf("seed lot %s: created=%t, err=%v", key, created, err)
		}
		return result
	}
	spread, crackers := newProduct("Синтетическая намазка"), newProduct("Синтетические крекеры")
	parent := lot(newProduct("Синтетический набор"), "buy-bundle", 1000, "piece")
	openArgs := map[string]any{
		"lot_id": parent.ID, "idempotency_key": "open-confirmed-bundle", "confirmed": true,
		"components": []map[string]any{
			{"product_id": spread.ID, "quantity_unit": "g", "quantity_milli": "100000"},
			{"product_id": crackers.ID, "quantity_unit": "g", "quantity_milli": "20000"},
		},
	}
	openBundle := func() mcpOpenedStockBundle {
		t.Helper()
		return decodeStockMealTool[mcpOpenedStockBundle](t, callMCPTool(t, client, openStockBundleTool, openArgs))
	}
	opened := openBundle()
	if opened.ParentLotID != parent.ID || len(opened.Components) != 2 ||
		opened.Components[0].ProductID != spread.ID || opened.Components[1].ProductID != crackers.ID ||
		opened.Components[0].LotID == opened.Components[1].LotID {
		t.Fatalf("invalid bundle: %+v", opened)
	}
	rest := NewHandler(store, testSessions{account: owner})
	assertCurrent := func(name string, amount int64) {
		t.Helper()
		got, err := store.CurrentInventory(ctx, owner, name, "g")
		if err != nil || got.MinQuantityMilli == nil || got.MaxQuantityMilli == nil ||
			*got.MinQuantityMilli != amount || *got.MaxQuantityMilli != amount {
			t.Fatalf("current %s = %+v, want %d, err=%v", name, got, amount, err)
		}
	}
	take := func(key string, component mcpOpenedStockBundleComponent, name string, grams int) {
		t.Helper()
		args := map[string]any{
			"idempotency_key": key, "name": name, "date": date, "grams": grams, "product_id": component.ProductID,
			"stock_debit": map[string]any{"lot_id": component.LotID, "quantity_unit": "g", "quantity_milli": fmt.Sprint(grams * 1000)},
		}
		first := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args))
		replay := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args))
		if first.Meal.ID == "" || !reflect.DeepEqual(replay, first) {
			t.Fatalf("stock meal replay changed: %+v, %+v", first, replay)
		}
	}
	take("first-half-crackers", opened.Components[1], crackers.Name, 10)
	expectStockBalance(t, rest, opened.Components[0].LotID, 100000)
	expectStockBalance(t, rest, opened.Components[1].LotID, 10000)
	take("second-half-crackers", opened.Components[1], crackers.Name, 10)
	take("five-percent-spread", opened.Components[0], spread.Name, 5)
	if replay := openBundle(); !reflect.DeepEqual(replay, opened) {
		t.Fatalf("opening receipt changed after consumption: %+v", replay)
	}
	expectStockBalance(t, rest, parent.ID, 0)
	expectStockBalance(t, rest, opened.Components[0].LotID, 95000)
	expectStockBalance(t, rest, opened.Components[1].LotID, 0)

	assertCurrent(spread.Name, 95000)
	assertCurrent(crackers.Name, 0)
	resolve := func(name string) nutrition.CurrentStockResolution {
		t.Helper()
		return decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": name}))
	}
	gotSpread := resolve(spread.Name)
	if gotSpread.HasPurchaseHistory || len(gotSpread.Candidates) != 1 || len(gotSpread.Candidates[0].Lots) != 1 ||
		gotSpread.Candidates[0].Lots[0].LotID != opened.Components[0].LotID || gotSpread.Candidates[0].Lots[0].QuantityMilli != "95000" {
		t.Fatalf("available component should trace back to the bundle without a new purchase: %+v", gotSpread)
	}
	if gotCrackers := resolve(crackers.Name); gotCrackers.HasPurchaseHistory || len(gotCrackers.Candidates) != 0 {
		t.Fatalf("finished component must be absent in stock and purchase history: %+v", gotCrackers)
	}
	snacks := newProduct("Синтетические снеки")
	pack := lot(snacks, "buy-snacks", 80000, "g")
	otherPack := lot(snacks, "buy-other-snacks", 90000, "g")
	assertCurrent(snacks.Name, 170000)
	pieceArgs := map[string]any{
		"idempotency_key": "earlier-snacks", "name": snacks.Name, "date": date,
		"product_id": snacks.ID, "pieces": "2", "source_text": "две штуки",
	}
	recordPieces := func() nutrition.Meal {
		t.Helper()
		return decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, recordPieceMealTool, pieceArgs))
	}
	previous := recordPieces()
	if previous.HouseholdPortion == nil || previous.HouseholdPortion.MassStatus != "unknown" ||
		previous.HouseholdPortion.QuantityMinMilli != 2000 || previous.Grams != 0 {
		t.Fatalf("prior snack must keep its count and unknown mass: %+v", previous)
	}
	if replay := recordPieces(); !reflect.DeepEqual(replay, previous) {
		t.Fatalf("piece meal replay changed: %+v", replay)
	}
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(before.Meals) != 4 {
		t.Fatalf("expected three weighed portions and one unknown snack: %+v", before)
	}
	finishArgs := map[string]any{"lot_id": pack.ID, "idempotency_key": "finish-confirmed-pack", "confirmed": true}
	finish := func() nutrition.FinishedStockLot {
		t.Helper()
		return decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, client, finishStockLotTool, finishArgs))
	}
	closed := finish()
	if closed.LotID != pack.ID || closed.FinishedAt.IsZero() {
		t.Fatalf("invalid finish receipt: %+v", closed)
	}
	if replay := finish(); !reflect.DeepEqual(replay, closed) {
		t.Fatalf("finish replay changed: %+v", replay)
	}
	expectStockBalance(t, rest, pack.ID, 0)
	expectStockBalance(t, rest, otherPack.ID, 90000)
	assertCurrent(snacks.Name, 90000)
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("finishing a pack must preserve nutrition diary: before=%+v after=%+v", before, after)
	}
}
