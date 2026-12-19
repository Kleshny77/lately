package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestLatestWakeProjectsNewMCPMealsBeforeNextNight(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		issuer   = "https://auth.example.test/realms/nutrition"
		resource = "https://mcp.example.test/mcp"
		wakeDay  = "2026-12-04"
		nextDay  = "2026-12-05"
		endDay   = "2026-12-07"
	)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "latest-wake", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"latest-wake": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "latest-wake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rest := NewHandler(store, testSessions{account: owner})

	saveNight := func(date, body string) {
		t.Helper()
		expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+date, "", body), http.StatusOK)
	}
	checkDay := func(date string, want map[string]nutrition.WakeFoodDayBasis) {
		t.Helper()
		webAndMobile := decode[nutrition.WakeFoodDayOverview](t, request(rest, http.MethodGet,
			"/v1/nutrition/food-days/"+date+"/overview", "", ""), http.StatusOK)
		chat := decodeStockMealTool[nutrition.WakeFoodDayOverview](t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": date}))
		if !reflect.DeepEqual(webAndMobile, chat) || chat.Summary.MealCount != int64(len(want)) {
			t.Fatalf("REST and MCP mismatch or wrong count for %s: %+v / %+v", date, webAndMobile, chat)
		}
		var protein *int64
		if len(want) > 0 {
			protein = new(int64(len(want)) * 5000)
		}
		if !reflect.DeepEqual(chat.Summary.KnownProtein, protein) {
			t.Fatalf("protein summary did not follow meal assignment for %s: %+v", date, chat.Summary)
		}
		got := make(map[string]nutrition.WakeFoodDayBasis)
		for _, meal := range chat.Meals {
			if _, duplicate := got[meal.ID]; duplicate {
				t.Fatalf("meal %s appears twice in %s", meal.ID, date)
			}
			got[meal.ID] = meal.Basis
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("day %s = %+v, want %+v", date, got, want)
		}
	}
	args := func(id, day, clock string) map[string]any {
		return map[string]any{"items": []map[string]any{{"recording": map[string]any{
			"idempotency_key": id, "name": "Вымышленный перекус", "date": day, "grams": 100,
			"consumed_at": day + "T" + clock + "+03:00", "protein_mg_per_100g": 5000,
		}}}}
	}
	record := func(arguments map[string]any) nutrition.Meal {
		t.Helper()
		result := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, client, "record_meal_items", arguments))
		if len(result.Items) != 1 || result.Items[0].Recording == nil {
			t.Fatalf("meal did not record: %+v", result)
		}
		return result.Items[0].Recording.Meal
	}
	const (
		fallback  = nutrition.WakeFoodDayRecordedDate
		confirmed = nutrition.WakeFoodDayConfirmedWake
	)

	saveNight("2026-12-01", foodDayNightBody(0, "2026-12-01T02:00:00+03:00", "2026-12-01T07:00:00+03:00", "Europe/Moscow"))
	firstArgs := args("after-midnight", nextDay, "01:00:00")
	first := record(firstArgs)
	second := record(args("near-wake", nextDay, "06:00:00"))
	checkDay(nextDay, map[string]nutrition.WakeFoodDayBasis{first.ID: fallback, second.ID: fallback})
	checkDay("2026-12-01", map[string]nutrition.WakeFoodDayBasis{})

	// The same endpoint accepts a confirmed candidate from the native sleep flows.
	saveNight(wakeDay, foodDayNightBody(0, wakeDay+"T02:00:00+03:00", wakeDay+"T07:00:00+03:00", "Europe/Moscow"))
	checkDay(wakeDay, map[string]nutrition.WakeFoodDayBasis{first.ID: confirmed, second.ID: confirmed})
	checkDay(nextDay, map[string]nutrition.WakeFoodDayBasis{})
	expectStockError(t, request(rest, http.MethodPut, foodDayNightTestPath+wakeDay, "",
		`{"revision":1,"starts_at":"2026-12-04T14:00:00+03:00","wakes_at":null,"time_zone":"Europe/Moscow"}`),
		http.StatusBadRequest, "invalid_request", "wakes_at")
	checkDay(wakeDay, map[string]nutrition.WakeFoodDayBasis{first.ID: confirmed, second.ID: confirmed})

	saveNight(nextDay, foodDayNightBody(0, nextDay+"T02:00:00+03:00", nextDay+"T07:00:00+03:00", "Europe/Moscow"))
	checkDay(wakeDay, map[string]nutrition.WakeFoodDayBasis{first.ID: confirmed})
	checkDay(nextDay, map[string]nutrition.WakeFoodDayBasis{second.ID: confirmed})
	if replay := record(firstArgs); !reflect.DeepEqual(replay, first) {
		t.Fatalf("late sleep changed the write receipt: %+v", replay)
	}

	atLimit := record(args("at-freshness-limit", endDay, "07:00:00"))
	pastLimit := record(args("past-freshness-limit", endDay, "07:00:00.000001"))
	checkDay(nextDay, map[string]nutrition.WakeFoodDayBasis{second.ID: confirmed, atLimit.ID: confirmed})
	checkDay(endDay, map[string]nutrition.WakeFoodDayBasis{pastLimit.ID: fallback})

	saveNight(nextDay, foodDayNightBody(1, nextDay+"T02:00:00+03:00", nextDay+"T11:00:00+03:00", "Europe/Moscow"))
	checkDay(wakeDay, map[string]nutrition.WakeFoodDayBasis{first.ID: confirmed, second.ID: confirmed})
	checkDay(nextDay, map[string]nutrition.WakeFoodDayBasis{atLimit.ID: confirmed, pastLimit.ID: confirmed})
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 4 || snapshot.Cursor != 4 {
		t.Fatalf("night changes or retry duplicated a meal: %+v", snapshot)
	}
	current := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+second.ID, "", ""), http.StatusOK)
	if !reflect.DeepEqual(current, second) {
		t.Fatalf("projection changed the stored date, time or revision: %+v", current)
	}
}
