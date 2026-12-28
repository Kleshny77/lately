package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestMealTimeCorrectionAcrossRESTAndOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		issuer   = "https://auth.example.test/realms/nutrition"
		resource = "https://mcp.example.test/mcp"
		previous = "2026-12-03"
		day      = "2026-12-04"
	)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "time-correction", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{}
	for token, authorized := range map[string][]string{
		"all":             scopes,
		"read-write":      {mcpauth.ScopeRead, mcpauth.ScopeWrite},
		"read-inventory":  {mcpauth.ScopeRead, mcpauth.ScopeInventoryWrite},
		"write-inventory": {mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite},
	} {
		verifier[token] = mcpauth.Principal{Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: authorized}
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", token)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	client := connect("all")
	rest := NewHandler(store, testSessions{account: owner})
	foreignREST := NewHandler(store, testSessions{account: "other-account"})
	for _, date := range []string{previous, day} {
		expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+date, "",
			foodDayNightBody(0, date+"T02:00:00+03:00", date+"T07:00:00+03:00", "Europe/Moscow")), http.StatusOK)
	}
	meal := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", "timed-meal", `{"name":"Тестовый приём","date":"2026-12-04","grams":100,"protein_mg_per_100g":5000,"consumed_at":"2026-12-04T06:00:00+03:00"}`), http.StatusCreated)
	path := "/v1/meals/" + meal.ID
	checkDay := func(date string, containsMeal bool) {
		t.Helper()
		webAndMobile := decode[nutrition.WakeFoodDayOverview](t, request(rest, http.MethodGet,
			"/v1/nutrition/food-days/"+date+"/overview", "", ""), http.StatusOK)
		chat := decodeStockMealTool[mcpWakeFoodDayOverview](t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": date}))
		if !reflect.DeepEqual(webAndMobile, chat.WakeFoodDayOverview) {
			t.Fatalf("REST/MCP mismatch for day %s: %+v / %+v", date, webAndMobile, chat)
		}
		if containsMeal {
			if len(chat.Meals) != 1 || chat.Meals[0].ID != meal.ID || chat.Summary.MealCount != 1 ||
				chat.Summary.KnownProtein == nil || *chat.Summary.KnownProtein != 5000 {
				t.Fatalf("meal not assigned once with protein to %s: %+v", date, chat)
			}
		} else if len(chat.Meals) != 0 || chat.Summary.MealCount != 0 || chat.Summary.KnownProtein != nil {
			t.Fatalf("unexpected meal or protein for %s: %+v", date, chat)
		}
	}
	checkDay(previous, false)
	checkDay(day, true)

	const operation = "correct-time"
	const rawTime = "2026-12-04T01:00:00.123456+03:00"
	const body = `{"revision":1,"consumed_at":"` + rawTime + `"}`
	args := map[string]any{"meal_id": meal.ID, "revision": 1, "idempotency_key": operation, "consumed_at": rawTime}
	for _, token := range []string{"read-write", "read-inventory"} {
		expectMCPToolUnavailable(t, connect(token), correctMealTimeTool, args)
	}
	expectStatus(t, request(foreignREST, http.MethodPatch, path+"/time", operation, body), http.StatusNotFound)
	expectUnauthorized(t, requestWithToken(rest, "", http.MethodPatch, path+"/time", operation, body))
	for _, invalidBody := range []string{`{"revision":1}`, `{"revision":1,"consumed_at":null}`, `{"revision":1,"consumed_at":"2026-12-04T01:00:00"}`, `{"revision":0,"consumed_at":"2026-12-04T01:00:00Z"}`} {
		expectStatus(t, request(rest, http.MethodPatch, path+"/time", "invalid-time", invalidBody), http.StatusBadRequest)
	}
	recorded := decode[mcpComponentStockMealResult](t, request(rest, http.MethodPatch, path+"/time", operation, body), http.StatusOK)
	expectedAt, _ := time.Parse(time.RFC3339Nano, rawTime)
	if recorded.Meal.ID != meal.ID || recorded.Meal.Date != day || recorded.Meal.Revision != 2 || recorded.Meal.Grams != meal.Grams ||
		recorded.Meal.ConsumedAt == nil || !recorded.Meal.ConsumedAt.Equal(expectedAt) || len(recorded.Components) != 0 {
		t.Fatalf("time correction changed unrelated facts: %+v", recorded)
	}
	replayed := callMCPTool(t, client, correctMealTimeTool, args)
	if result := decodeStockMealTool[mcpComponentStockMealResult](t, replayed); !reflect.DeepEqual(result, recorded) || len(replayed.Content) != 2 {
		t.Fatalf("MCP exact retry did not retain original receipt and current day: %+v", replayed)
	}
	withoutRead := callMCPTool(t, connect("write-inventory"), correctMealTimeTool, args)
	if result := decodeStockMealTool[mcpComponentStockMealResult](t, withoutRead); !reflect.DeepEqual(result, recorded) || len(withoutRead.Content) != 1 {
		t.Fatalf("write-only retry should contain only receipt: %+v", withoutRead)
	}
	checkDay(previous, true)
	checkDay(day, false)
	expectMCPToolError(t, callMCPTool(t, client, correctMealTimeTool, map[string]any{
		"meal_id": meal.ID, "revision": 1, "idempotency_key": operation, "consumed_at": "2026-12-04T03:00:00+03:00",
	}), apiError{Code: "operation_id_reused"})
	expectStatus(t, request(rest, http.MethodPatch, path+"/time", "stale-time", body), http.StatusConflict)

	second := decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, correctMealTimeTool, map[string]any{
		"meal_id": meal.ID, "revision": 2, "idempotency_key": "correct-time-again", "consumed_at": "2026-12-03T23:00:00-04:00",
	}))
	if second.Meal.ID != meal.ID || second.Meal.Date != previous || second.Meal.Revision != 3 ||
		second.Meal.ConsumedAt == nil || !second.Meal.ConsumedAt.Equal(*meal.ConsumedAt) {
		t.Fatalf("second correction: %+v", second)
	}
	checkDay(previous, false)
	checkDay(day, true)
	retry := decode[mcpComponentStockMealResult](t, request(rest, http.MethodPatch, path+"/time", operation, body), http.StatusOK)
	if !reflect.DeepEqual(retry, recorded) {
		t.Fatalf("old retry changed its receipt: %+v", retry)
	}
	checkDay(previous, false)
	checkDay(day, true)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 1 || snapshot.Cursor != 3 || snapshot.Meals[0].Revision != 3 {
		t.Fatalf("corrections or retries duplicated meal or revision: %+v", snapshot)
	}

	// A correction can also move an existing debit to the only eligible earlier lot.
	product, err := store.CreateProduct(ctx, owner, "Вымышленный йогурт")
	if err != nil {
		t.Fatal(err)
	}
	purchase := func(key, hour string) nutrition.StockLot {
		t.Helper()
		at, err := time.Parse(time.RFC3339, day+"T"+hour+":00:00+03:00")
		if err != nil {
			t.Fatal(err)
		}
		lot, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: at, QuantityMilli: 3000, QuantityUnit: "piece",
		})
		if err != nil || !created {
			t.Fatalf("fixture purchase: %+v %v", lot, err)
		}
		return lot
	}
	early, late := purchase("earlier-yogurt", "11"), purchase("later-yogurt", "18")
	stockMeal := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", map[string]any{
		"idempotency_key": "eat-yogurt", "name": product.Name, "product_id": product.ID,
		"date": day, "consumed_at": day + "T20:00:00+03:00", "grams": 200,
		"stock_debit": map[string]any{"lot_id": late.ID, "quantity_milli": "1000", "quantity_unit": "piece"},
	}))
	if stockMeal.StockDebit.Status != "completed" || stockMeal.StockDebit.Debit == nil || stockMeal.StockDebit.Debit.LotID != late.ID {
		t.Fatalf("original yogurt debit: %+v", stockMeal)
	}
	balance := func(lot nutrition.StockLot, want int64) {
		t.Helper()
		current := decode[nutrition.StockLot](t, request(rest, http.MethodGet, lotsPath+"/"+lot.ID, "", ""), http.StatusOK)
		if current.RemainingQuantityMilli != want {
			t.Fatalf("lot %s remaining %d, want %d", lot.ID, current.RemainingQuantityMilli, want)
		}
	}
	balance(early, 3000)
	balance(late, 2000)
	stockArgs := map[string]any{"meal_id": stockMeal.Meal.ID, "revision": 1,
		"idempotency_key": "correct-yogurt-time", "consumed_at": day + "T15:00:00+03:00"}
	corrected := decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, correctMealTimeTool, stockArgs))
	if corrected.Meal.ID != stockMeal.Meal.ID || corrected.Meal.Revision != 2 || len(corrected.Components) != 1 ||
		corrected.Components[0].Status != "completed" ||
		!reflect.DeepEqual(corrected.Components[0].Debit, &mcpStockDebit{LotID: early.ID, QuantityMilli: "1000", QuantityUnit: "piece"}) {
		t.Fatalf("MCP correction did not report the reassigned debit: %+v", corrected)
	}
	balance(early, 2000)
	balance(late, 3000)
	if replay := decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, correctMealTimeTool, stockArgs)); !reflect.DeepEqual(replay, corrected) {
		t.Fatalf("stock correction retry changed receipt: %+v", replay)
	}
	balance(early, 2000)
	balance(late, 3000)
	snapshot = decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 2 || snapshot.Cursor != 5 {
		t.Fatalf("stock correction created duplicate meal or event: %+v", snapshot)
	}
}
