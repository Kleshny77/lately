package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

const (
	foodDaySettingsPath   = "/v1/nutrition/food-day-settings"
	foodDayBoundariesPath = "/v1/nutrition/food-day-boundaries/"
	foodDaySummaryPath    = "/v1/nutrition/food-days/"
)

func TestFoodDayRESTAndOAuthMCPSyncSameAccount(t *testing.T) {
	ctx := t.Context()
	store, pool := openStore(t, testDatabase(t))
	const (
		previous = "2024-04-03"
		day      = "2024-04-04"
		later    = "2024-04-05"
		other    = "other-account"
		issuer   = "https://auth.example.test/realms/pilot"
		resource = "https://mcp.example.test/mcp"
		login    = "synthetic-development-key"
	)
	verifier, err := accounts.NewDevVerifier(login)
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, verifier, owner)
	rest := NewHandler(store, sessions)
	signIn := func(service *accounts.Service) string {
		t.Helper()
		session, err := service.Login(ctx, login)
		if err != nil {
			t.Fatal(err)
		}
		return session.AccessToken
	}
	session := signIn(sessions)
	otherSession := signIn(accounts.NewService(pool, verifier, other))
	ownerRequest := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := requestWithToken(rest, session, method, path, "", body)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("account food day response can be cached")
		}
		return w
	}
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: "food-day-owner", ClientID: "pilot-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1, $2, $3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	chat, err := NewOAuthMCPHandler(store, resource, issuer, oauthReadTestVerifier{
		"read":  {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeRead}},
		"write": {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}},
	}, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(chat)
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
	read, write := connect("read"), connect("write")
	args := map[string]any{"date": day}
	expectMCPToolUnavailable(t, write, foodDaySummaryToolName, args)
	expectMCPToolUnavailable(t, read, "save_food_day_boundary", args)
	expectStatus(t, requestWithToken(rest, "read", http.MethodPut, foodDayBoundariesPath+day, "", "{}"), http.StatusUnauthorized)
	expectStatus(t, requestWithToken(rest, "", http.MethodGet, foodDaySummaryPath+day, "", ""), http.StatusUnauthorized)

	expectCode := func(w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if got := decode[apiError](t, w, status); got.Code != code {
			t.Fatalf("got %+v, want %s", got, code)
		}
	}
	expectCode(ownerRequest(http.MethodGet, foodDaySettingsPath, ""), http.StatusNotFound, "food_day_settings_not_found")
	expectCode(ownerRequest(http.MethodGet, foodDaySummaryPath+day, ""), http.StatusConflict, "food_day_time_zone_required")
	expectMCPToolError(t, callMCPTool(t, read, foodDaySummaryToolName, args), apiError{Code: "food_day_time_zone_required"})
	expectMCPToolError(t, callMCPTool(t, read, foodDaySummaryToolName, map[string]any{"date": "2024-02-31"}),
		apiError{Code: "invalid_request", Field: "date"})
	expectStatus(t, ownerRequest(http.MethodPut, foodDaySettingsPath, `{"time_zone":"Local","bedtime":null}`), http.StatusBadRequest)
	expectStatus(t, ownerRequest(http.MethodPut, foodDaySettingsPath, `{"time_zone":"Europe/Moscow","bedtime":"3:00"}`), http.StatusBadRequest)
	expectStatus(t, ownerRequest(http.MethodPut, foodDaySettingsPath, `{"time_zone":"Europe/Moscow","bedtime":null}`), http.StatusOK)
	expectMCPToolUnavailable(t, read, foodDaySummaryToolName, map[string]any{"date": day, "account_id": other})
	if got := decode[nutrition.FoodDaySettings](t, ownerRequest(http.MethodGet, foodDaySettingsPath, ""), http.StatusOK); got.TimeZone != "Europe/Moscow" || got.Bedtime != nil {
		t.Fatalf("settings: %+v", got)
	}

	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: "Тестовый йогурт"})
	if err != nil {
		t.Fatal(err)
	}
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "food-day-stock", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Date(2024, 4, 3, 5, 0, 0, 0, time.UTC), QuantityMilli: 3000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("fixture lot: %+v (%v)", lot, err)
	}
	add := func(account, name, date, timestamp string, protein int, debit *nutrition.StockDebit) {
		t.Helper()
		meal := nutrition.CreateMeal{Name: name, Date: date, Grams: 100, ProteinMgPer100g: &protein, StockDebit: debit}
		if timestamp != "" {
			at, err := time.Parse(time.RFC3339, timestamp)
			if err != nil {
				t.Fatal(err)
			}
			meal.ConsumedAt = &at
		}
		if _, err := store.Create(ctx, account, name, meal); err != nil {
			t.Fatal(err)
		}
	}
	add(owner, "previous", previous, "2024-04-03T11:00:00+03:00", 1000, nil)
	add(owner, "on-boundary", day, "2024-04-04T00:45:00+03:00", 2000, nil)
	add(owner, "late-meal", day, "2024-04-04T01:00:00+03:00", 4000,
		&nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"})
	add(owner, "new-day", day, "2024-04-04T03:00:00+03:00", 8000, nil)
	add(owner, "calendar-only", day, "", 16000, nil)
	add(owner, "later", later, "2024-04-05T05:00:00+03:00", 32000, nil)
	add(other, "another-account", day, "2024-04-04T05:00:00+03:00", 64000, nil)

	snapshot := func() nutrition.SyncSnapshot {
		t.Helper()
		return decode[nutrition.SyncSnapshot](t, ownerRequest(http.MethodGet, "/v1/sync/snapshot", ""), http.StatusOK)
	}
	stock := func() nutrition.StockLot {
		t.Helper()
		got, err := store.StockLot(ctx, owner, lot.ID)
		if err != nil || got.RemainingQuantityMilli != 2000 {
			t.Fatalf("stock lot: %+v (%v)", got, err)
		}
		return got
	}
	calendar := func() nutrition.Summary {
		t.Helper()
		return decode[nutrition.Summary](t, ownerRequest(http.MethodGet, "/v1/nutrition/days/"+day, ""), http.StatusOK)
	}
	before, beforeStock, beforeCalendar := snapshot(), stock(), calendar()
	checkSummary := func(date string, count, known int64) {
		t.Helper()
		response := ownerRequest(http.MethodGet, foodDaySummaryPath+date, "")
		restSummary := decode[nutrition.Summary](t, response, http.StatusOK)
		mcpSummary := callMCPTool(t, read, foodDaySummaryToolName, map[string]any{"date": date})
		if mcpSummary.IsError || !mcpSummaryMatchesHTTP(t, response, mcpSummary) {
			t.Fatalf("REST %s differs from MCP %+v", response.Body, mcpSummary)
		}
		if restSummary.Date != date || restSummary.MealCount != count || restSummary.ProteinCount != count ||
			(known == 0 && restSummary.KnownProtein != nil) || (known != 0 && (restSummary.KnownProtein == nil || *restSummary.KnownProtein != known)) {
			t.Fatalf("summary %s: %+v, wanted %d meals, %d mg", date, restSummary, count, known)
		}
	}
	checkDays := func(previousCount, previousKnown, count, known int64) {
		t.Helper()
		checkSummary(previous, previousCount, previousKnown)
		checkSummary(day, count, known)
		checkSummary(later, 1, 32000)
	}
	checkDays(3, 7000, 1, 8000)
	checkSummary("2024-04-07", 0, 0)
	boundaryPath := foodDayBoundariesPath + day
	if got := decode[nutrition.FoodDayBoundary](t, ownerRequest(http.MethodGet, boundaryPath, ""), http.StatusOK); got.Date != day || got.Revision != 0 || got.StartsAt != nil || got.TimeZone != nil {
		t.Fatalf("initial boundary: %+v", got)
	}
	const confirm = `{"revision":0,"starts_at":"2024-04-04T00:45:00+03:00","time_zone":"Europe/Moscow"}`
	saved := ownerRequest(http.MethodPut, boundaryPath, confirm)
	if boundary := decode[nutrition.FoodDayBoundary](t, saved, http.StatusOK); boundary.Revision != 1 || boundary.StartsAt == nil || boundary.TimeZone == nil {
		t.Fatalf("saved boundary: %+v", boundary)
	}
	if replay := ownerRequest(http.MethodPut, boundaryPath, confirm); replay.Code != http.StatusOK || replay.Body.String() != saved.Body.String() {
		t.Fatalf("replayed boundary: %s", replay.Body)
	}
	if fetched := ownerRequest(http.MethodGet, boundaryPath, ""); fetched.Code != http.StatusOK || fetched.Body.String() != saved.Body.String() {
		t.Fatalf("fetched boundary: %s", fetched.Body)
	}
	checkDays(1, 1000, 3, 14000)
	emptyOther := requestWithToken(rest, otherSession, http.MethodGet, boundaryPath, "", "")
	if got := decode[nutrition.FoodDayBoundary](t, emptyOther, http.StatusOK); got.Revision != 0 || got.StartsAt != nil {
		t.Fatalf("other account sees owner boundary: %+v", got)
	}
	expectCode(requestWithToken(rest, otherSession, http.MethodGet, foodDaySummaryPath+day, "", ""), http.StatusConflict, "food_day_time_zone_required")
	const correction = `{"revision":1,"starts_at":"2024-04-04T00:45:00.000000001+03:00","time_zone":"Europe/Moscow"}`
	fixed := decode[nutrition.FoodDayBoundary](t, ownerRequest(http.MethodPut, boundaryPath, correction), http.StatusOK)
	if fixed.Revision != 2 || fixed.StartsAt == nil || fixed.StartsAt.Nanosecond() != 1000 {
		t.Fatalf("corrected boundary: %+v", fixed)
	}
	checkDays(2, 3000, 2, 12000)
	const revoke = `{"revision":2,"starts_at":null,"time_zone":null}`
	for range 2 {
		got := decode[nutrition.FoodDayBoundary](t, ownerRequest(http.MethodPut, boundaryPath, revoke), http.StatusOK)
		if got.Date != day || got.Revision != 3 || got.StartsAt != nil || got.TimeZone != nil {
			t.Fatalf("withdrawn boundary: %+v", got)
		}
	}
	expectCode(ownerRequest(http.MethodPut, boundaryPath, confirm), http.StatusConflict, "food_day_boundary_conflict")
	expectCode(ownerRequest(http.MethodPut, boundaryPath, correction), http.StatusConflict, "food_day_boundary_conflict")
	checkDays(3, 7000, 1, 8000)
	expectStatus(t, ownerRequest(http.MethodPut, foodDaySettingsPath, `{"time_zone":"Europe/Moscow","bedtime":"00:30"}`), http.StatusOK)
	checkDays(1, 1000, 3, 14000)
	if after := snapshot(); !reflect.DeepEqual(before, after) ||
		!reflect.DeepEqual(beforeStock, stock()) || !reflect.DeepEqual(beforeCalendar, calendar()) {
		t.Fatalf("food-day operations changed calendar records or stock: before %+v, after %+v", before, after)
	}
}

func mcpSummaryMatchesHTTP(t *testing.T, response *httptest.ResponseRecorder, result *mcp.CallToolResult) bool {
	t.Helper()
	var restPayload, mcpPayload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &restPayload); err != nil {
		t.Fatal(err)
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(structured, &mcpPayload); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(restPayload, mcpPayload)
}

func TestFoodDayBoundaryKeepsFallbackOnWithdrawal(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	rest := NewHandler(store, testSessions{account: owner})
	put := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return request(rest, http.MethodPut, path, "", body)
	}
	const pending = foodDayBoundariesPath + "2024-04-02"
	const revokeBeforeSave = `{"revision":0,"starts_at":null,"time_zone":null}`
	for range 2 {
		got := decode[nutrition.FoodDayBoundary](t, put(pending, revokeBeforeSave), http.StatusOK)
		if got.Revision != 1 || got.StartsAt != nil || got.TimeZone != nil {
			t.Fatalf("explicit withdrawal of absent boundary: %+v", got)
		}
	}
	expectStatus(t, put(foodDaySettingsPath, `{"time_zone":"UTC","bedtime":null}`), http.StatusOK)
	late := put(pending, `{"revision":0,"starts_at":"2024-04-02T00:45:00Z","time_zone":"UTC"}`)
	if got := decode[apiError](t, late, http.StatusConflict); got.Code != "food_day_boundary_conflict" {
		t.Fatalf("unexpected late confirmation response: %+v", got)
	}
	const first, next = foodDayBoundariesPath + "2024-04-03", foodDayBoundariesPath + "2024-04-04"
	expectStatus(t, put(next, `{"revision":0,"starts_at":"2024-04-04T11:00:00Z","time_zone":"UTC"}`), http.StatusOK)
	for _, response := range []*httptest.ResponseRecorder{
		put(first, `{"revision":0,"starts_at":"2024-04-03T23:00:00-10:00","time_zone":"Etc/GMT+10"}`),
		put(foodDaySettingsPath, `{"time_zone":"Pacific/Kiritimati","bedtime":"00:00"}`),
	} {
		got := decode[apiError](t, response, http.StatusConflict)
		if got.Code != "food_day_boundary_order" {
			t.Fatalf("unexpected order conflict: %+v", got)
		}
	}
	expectStatus(t, put(first, `{"revision":0,"starts_at":"2024-04-03T22:00:00Z","time_zone":"UTC"}`), http.StatusOK)
	expectStatus(t, put(next, `{"revision":1,"starts_at":null,"time_zone":null}`), http.StatusOK)
	expectStatus(t, put(first, `{"revision":1,"starts_at":null,"time_zone":null}`), http.StatusOK)
	for _, date := range []string{"2024-04-02", "2024-04-03", "2024-04-04"} {
		expectStatus(t, request(rest, http.MethodGet, foodDaySummaryPath+date, "", ""), http.StatusOK)
	}
}
