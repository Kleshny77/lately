package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestWakeFoodDayOverviewRequiresSessionAndDate(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	path := func(date string) string { return "/v1/nutrition/food-days/" + date + "/overview" }
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, path("2026-12-04"), "", ""))
	expectStockError(t, request(handler, http.MethodGet, path("2026-02-29"), "", ""), http.StatusBadRequest, "invalid_request", "date")
	expectStockError(t, request(handler, http.MethodGet, path("2026-12-04")+"?account_id=other-account", "", ""), http.StatusBadRequest, "invalid_request", "query")
}

func TestWakeFoodDayOverviewRESTAndMCPUseTheSameSnapshotRules(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		previous = "2026-12-03"
		today    = "2026-12-04"
		other    = "other-account"
		issuer   = "https://auth.example.test/realms/food"
		resource = "https://mcp.example.test/mcp"
	)
	rest := NewHandler(store, testSessions{account: owner})
	otherREST := NewHandler(store, testSessions{account: other})
	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	for _, account := range []string{owner, other} {
		binding := mcpauth.GrantBinding{Issuer: issuer, Subject: account, ClientID: "food-day-" + account, Resource: resource}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}); err != nil {
			t.Fatal(err)
		}
		verifier[account] = mcpauth.Principal{Issuer: issuer, Subject: account, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeRead}}
	}
	writeOnly := verifier[owner]
	writeOnly.Scopes = []string{mcpauth.ScopeWrite}
	verifier["write-only"] = writeOnly
	mcpHandler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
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
	client, otherClient := connect(owner), connect(other)
	expectMCPToolUnavailable(t, connect("write-only"), wakeFoodDayToolName, map[string]any{"date": today})
	expectMCPToolError(t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": "2026-02-29"}), apiError{Code: "invalid_request", Field: "date"})

	product, err := store.CreateProduct(ctx, owner, "Условная порция")
	if err != nil {
		t.Fatal(err)
	}
	composition, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []nutrition.ProductNutrientInput{
			{NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(100000))},
			{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(1000))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	add := func(label string, grams int, clock string) nutrition.Meal {
		t.Helper()
		timestamp := ""
		if clock != "" {
			timestamp = fmt.Sprintf(`,"consumed_at":%q`, today+"T"+clock+":00+03:00")
		}
		body := fmt.Sprintf(`{"name":%q,"date":%q,"grams":%d,"composition_version_id":%q%s}`,
			label, today, grams, composition.ID, timestamp)
		return decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", label, body), http.StatusCreated)
	}
	early := add("early-time", 200, "03:00")
	midpoint := add("midpoint-time", 300, "04:30")
	untimed := add("recorded-only", 400, "")
	foreign := decode[nutrition.Meal](t, request(otherREST, http.MethodPost, "/v1/meals", "another-account-meal",
		`{"name":"Другой аккаунт","date":"2026-12-04","grams":100,"protein_mg_per_100g":0}`), http.StatusCreated)

	snapshotBefore := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	calendarBefore := decode[nutrition.WeekSummary](t, request(rest, http.MethodGet, "/v1/nutrition/weeks/"+today, "", ""), http.StatusOK)
	check := func(rest http.Handler, client *mcp.ClientSession, date string, protein *int64, energy *string, expected map[string]string) {
		t.Helper()
		read := request(rest, http.MethodGet, "/v1/nutrition/food-days/"+date+"/overview", "", "")
		api := decode[nutrition.WakeFoodDayOverview](t, read, http.StatusOK)
		mcp := decodeStockMealTool[nutrition.WakeFoodDayOverview](t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": date}))
		if !reflect.DeepEqual(api, mcp) || read.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("REST and MCP disagree for %s: %+v / %+v (%s)", date, api, mcp, read.Header().Get("Cache-Control"))
		}
		if api.Meals == nil || api.Summary.Date != date || api.Summary.MealCount != int64(len(expected)) ||
			!reflect.DeepEqual(api.Summary.KnownProtein, protein) || !reflect.DeepEqual(api.Summary.KnownEnergyKcal, energy) {
			t.Fatalf("overview for %s: %s", date, read.Body)
		}
		basis := make(map[string]string, len(api.Meals))
		for _, entry := range api.Meals {
			if _, duplicate := basis[entry.ID]; duplicate || entry.RecordedDate != today {
				t.Fatalf("invalid meal projection: %+v", entry)
			}
			basis[entry.ID] = string(entry.Basis)
		}
		if !reflect.DeepEqual(basis, expected) {
			t.Fatalf("meals for %s = %v, want %v", date, basis, expected)
		}
	}
	const wake, recorded = "confirmed_wake", "recorded_date"
	allRecorded := map[string]string{early.ID: recorded, midpoint.ID: recorded, untimed.ID: recorded}
	noMeals := map[string]string{}
	check(rest, client, today, new(int64(9000)), new("900"), allRecorded)
	check(rest, client, previous, nil, nil, noMeals)
	check(otherREST, otherClient, today, new(int64(0)), nil, map[string]string{foreign.ID: recorded})

	save := func(date, body string) {
		t.Helper()
		expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+date, "", body), http.StatusOK)
	}
	save(previous, foodDayNightBody(0, "2026-12-03T02:00:00+03:00", "2026-12-03T07:00:00+03:00", "Europe/Moscow"))
	confirm := foodDayNightBody(0, "2026-12-04T02:00:00+03:00", "2026-12-04T07:00:00+03:00", "Europe/Moscow")
	save(today, confirm)
	save(today, confirm)
	check(rest, client, previous, new(int64(2000)), new("200"), map[string]string{early.ID: wake})
	check(rest, client, today, new(int64(7000)), new("700"), map[string]string{midpoint.ID: recorded, untimed.ID: recorded})
	save(today, foodDayNightBody(1, "2026-12-04T02:00:00+03:00", "2026-12-04T08:00:00+03:00", "Europe/Moscow"))
	check(rest, client, today, new(int64(4000)), new("400"), map[string]string{untimed.ID: recorded})
	check(rest, client, previous, new(int64(5000)), new("500"), map[string]string{early.ID: wake, midpoint.ID: wake})
	save(today, `{"revision":2,"starts_at":null,"wakes_at":null,"time_zone":null}`)
	check(rest, client, previous, nil, nil, noMeals)
	check(rest, client, today, new(int64(9000)), new("900"), allRecorded)
	check(otherREST, otherClient, today, new(int64(0)), nil, map[string]string{foreign.ID: recorded})

	snapshotAfter := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	calendarAfter := decode[nutrition.WeekSummary](t, request(rest, http.MethodGet, "/v1/nutrition/weeks/"+today, "", ""), http.StatusOK)
	if !reflect.DeepEqual(snapshotBefore, snapshotAfter) || !reflect.DeepEqual(calendarBefore, calendarAfter) {
		t.Fatal("night changes altered the original meal facts or calendar summary")
	}

	beforeCutoff := add("before-default-cutoff", 100, "02:59")
	atConfiguredCutoff := add("at-configured-cutoff", 100, "04:00")
	beforePreferences := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	readPreferences := func(handler http.Handler) nutrition.FoodDayPreferences {
		t.Helper()
		return decode[nutrition.FoodDayPreferences](t, request(handler, http.MethodGet, foodDayPreferencesPath, "", ""), http.StatusOK)
	}
	if got := readPreferences(rest); got.TimeZone != nil || got.Bedtime != nil {
		t.Fatalf("new account acquired preferences: %+v", got)
	}
	for _, body := range []string{
		`{"time_zone":"Local","bedtime":null}`, `{"time_zone":"Europe/Moscow"}`,
		`{"time_zone":"Europe/Moscow","bedtime":"24:00"}`, `{"time_zone":"Europe/Moscow","bedtime":null,"account_id":"other"}`,
	} {
		expectStatus(t, request(rest, http.MethodPut, foodDayPreferencesPath, "", body), http.StatusBadRequest)
	}
	setPreferences := func(bedtime string) nutrition.FoodDayPreferences {
		t.Helper()
		body := fmt.Sprintf(`{"time_zone":"Europe/Moscow","bedtime":%s}`, bedtime)
		return decode[nutrition.FoodDayPreferences](t, request(rest, http.MethodPut, foodDayPreferencesPath, "", body), http.StatusOK)
	}
	setPreferences("null")
	const defaultBasis, configuredBasis = "default_boundary", "configured_bedtime"
	check(rest, client, previous, new(int64(1000)), new("100"), map[string]string{beforeCutoff.ID: defaultBasis})
	check(rest, client, today, new(int64(10000)), new("1000"), map[string]string{
		early.ID: defaultBasis, midpoint.ID: defaultBasis, untimed.ID: recorded, atConfiguredCutoff.ID: defaultBasis,
	})
	configured := setPreferences(`"04:00"`)
	if !reflect.DeepEqual(configured, readPreferences(rest)) || configured.TimeZone == nil || *configured.TimeZone != "Europe/Moscow" ||
		configured.Bedtime == nil || *configured.Bedtime != "04:00" {
		t.Fatalf("saved preferences did not round-trip: %+v", configured)
	}
	check(rest, client, previous, new(int64(3000)), new("300"), map[string]string{
		beforeCutoff.ID: configuredBasis, early.ID: configuredBasis,
	})
	check(rest, client, today, new(int64(8000)), new("800"), map[string]string{
		midpoint.ID: configuredBasis, atConfiguredCutoff.ID: configuredBasis, untimed.ID: recorded,
	})
	save(today, foodDayNightBody(3, "2026-12-04T02:00:00+03:00", "2026-12-04T07:00:00+03:00", "Europe/Moscow"))
	check(rest, client, previous, new(int64(4000)), new("400"), map[string]string{
		beforeCutoff.ID: wake, early.ID: wake, atConfiguredCutoff.ID: wake,
	})
	check(rest, client, today, new(int64(7000)), new("700"), map[string]string{midpoint.ID: recorded, untimed.ID: recorded})
	save(today, `{"revision":4,"starts_at":null,"wakes_at":null,"time_zone":null}`)
	check(rest, client, previous, new(int64(3000)), new("300"), map[string]string{
		beforeCutoff.ID: configuredBasis, early.ID: configuredBasis,
	})
	check(otherREST, otherClient, today, new(int64(0)), nil, map[string]string{foreign.ID: recorded})
	if got := readPreferences(otherREST); got.TimeZone != nil || got.Bedtime != nil {
		t.Fatalf("preferences leaked across accounts: %+v", got)
	}
	if got := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK); !reflect.DeepEqual(got, beforePreferences) {
		t.Fatal("changing the fallback modified original meal facts or the sync cursor")
	}
}
