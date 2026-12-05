package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestMealLifecycleAcrossRESTAndOAuthMCP(t *testing.T) {
	const (
		day           = "2026-11-24"
		resource      = "https://mcp.example.test/mcp"
		issuer        = "https://auth.example.test/realms/pilot"
		credential    = "synthetic-lifecycle-token"
		targetName    = "Тестовый приём"
		createKey     = "create-lifecycle-meal"
		correctKey    = "correct-lifecycle-meal"
		deleteKey     = "delete-lifecycle-meal"
		dailyPath     = "/v1/nutrition/days/" + day
		foodDayPath   = "/v1/nutrition/food-days/" + day + "/overview"
		proteinPer100 = 10000
	)
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	binding := mcpauth.GrantBinding{
		Issuer: issuer, Subject: "lifecycle-owner", ClientID: "lifecycle-client", Resource: resource,
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3)`, binding.Issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, oauthReadTestVerifier{
		credential: {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes},
	}, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", credential)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	const developmentKey = "synthetic-lifecycle-login"
	verifier, err := accounts.NewDevVerifier(developmentKey)
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, verifier, owner)
	session, err := sessions.Login(ctx, developmentKey)
	if err != nil {
		t.Fatal(err)
	}
	rest := NewHandler(store, sessions)
	send := func(method, path, key, body string) *httptest.ResponseRecorder {
		return requestWithToken(rest, session.AccessToken, method, path, key, body)
	}
	mealBody := func(name string, grams int) string {
		return fmt.Sprintf(`{"name":%q,"date":%q,"grams":%d,"protein_mg_per_100g":%d}`, name, day, grams, proteinPer100)
	}
	assertMeal := func(t *testing.T, meal nutrition.Meal, name string, revision int64, grams, protein int) {
		t.Helper()
		if meal.ID == "" || meal.Name != name || meal.Date != day || meal.Revision != revision ||
			meal.Grams != grams || meal.ProteinMg == nil || *meal.ProteinMg != protein {
			t.Fatalf("unexpected meal: %+v, want %s on %s at revision %d with %d g and %d mg", meal, name, day, revision, grams, protein)
		}
	}
	assertState := func(t *testing.T, cursor, total int64, meals ...nutrition.Meal) {
		t.Helper()
		for _, want := range meals {
			detail := decode[nutrition.Meal](t, send(http.MethodGet, "/v1/meals/"+want.ID, "", ""), http.StatusOK)
			mcpMeal := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "get_meal", map[string]any{"meal_id": want.ID}))
			if !reflect.DeepEqual(detail, want) || !reflect.DeepEqual(mcpMeal, want) {
				t.Fatalf("REST and MCP disagree for %s: REST %+v, MCP %+v, want %+v", want.ID, detail, mcpMeal, want)
			}
		}

		snapshot := decode[nutrition.SyncSnapshot](t, send(http.MethodGet, snapshotPath, "", ""), http.StatusOK)
		dayMeals := decode[nutrition.DayMeals](t, send(http.MethodGet, dailyPath+"/meals", "", ""), http.StatusOK)
		mcpMeals := decodeStockMealTool[nutrition.RepeatMealCandidates](t, callMCPTool(t, client, listMealsForDateTool, map[string]any{"date": day}))
		if snapshot.Cursor != cursor || len(snapshot.Meals) != len(meals) || dayMeals.Date != day || len(dayMeals.Meals) != len(meals) {
			t.Fatalf("unexpected snapshot or day list at cursor %d: snapshot %+v, day %+v", cursor, snapshot, dayMeals)
		}
		if mcpMeals.Date != day || mcpMeals.Truncated || len(mcpMeals.Meals) != len(meals) {
			t.Fatalf("unexpected MCP day list at cursor %d: %+v", cursor, mcpMeals)
		}
		synced := make(map[string]nutrition.Meal, len(snapshot.Meals))
		for _, meal := range snapshot.Meals {
			synced[meal.ID] = meal
		}
		contributions := make(map[string]*int64, len(dayMeals.Meals))
		for _, meal := range dayMeals.Meals {
			contributions[meal.ID] = meal.ProteinMg
		}
		candidates := make(map[string]nutrition.RepeatMealCandidate, len(mcpMeals.Meals))
		for _, meal := range mcpMeals.Meals {
			candidates[meal.MealID] = meal
		}
		for _, want := range meals {
			if !reflect.DeepEqual(synced[want.ID], want) {
				t.Fatalf("sync meal %s = %+v, want %+v", want.ID, synced[want.ID], want)
			}
			if got := contributions[want.ID]; got == nil || *got != int64(*want.ProteinMg) {
				t.Fatalf("day list protein for %s = %v, want %d mg", want.ID, got, *want.ProteinMg)
			}
			if got, found := candidates[want.ID]; !found || got.Name != want.Name || got.Grams != want.Grams || got.Revision != want.Revision {
				t.Fatalf("MCP day list meal %s = %+v, want %s at revision %d with %d g", want.ID, got, want.Name, want.Revision, want.Grams)
			}
		}

		count := int64(len(meals))
		wantSummary := nutrition.Summary{
			Date: day, MealCount: count, ProteinCount: count, KnownProtein: &total,
			TotalProteinMg: &nutrition.AmountRange{Min: total, Max: total},
		}
		daily := decode[nutrition.Summary](t, send(http.MethodGet, dailyPath, "", ""), http.StatusOK)
		week := decode[nutrition.WeekSummary](t, send(http.MethodGet, "/v1/nutrition/weeks/"+day, "", ""), http.StatusOK)
		mcpSummary := decodeStockMealTool[dailyProteinChangeResult](t, callMCPTool(t, client, dailyProteinChangeTool, map[string]any{"date": day}))
		if !reflect.DeepEqual(daily, wantSummary) || !reflect.DeepEqual(mcpSummary.CurrentSummary, wantSummary) ||
			week.To != day || len(week.Days) != 7 || !reflect.DeepEqual(week.Days[6].Summary, wantSummary) {
			t.Fatalf("daily, weekly or MCP summary disagrees: daily %+v, week %+v, MCP %+v, want %+v",
				daily, week, mcpSummary.CurrentSummary, wantSummary)
		}

		// With no consumption times the mobile projection uses the recorded date.
		overview := decode[nutrition.WakeFoodDayOverview](t, send(http.MethodGet, foodDayPath, "", ""), http.StatusOK)
		mcpOverview := decodeStockMealTool[nutrition.WakeFoodDayOverview](t,
			callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": day}))
		wantProjected := make([]nutrition.WakeFoodDayMeal, 0, len(dayMeals.Meals))
		for _, portion := range dayMeals.Meals {
			wantProjected = append(wantProjected, nutrition.WakeFoodDayMeal{
				DayMealPortion: portion, RecordedDate: day, Basis: nutrition.WakeFoodDayRecordedDate,
			})
		}
		if !reflect.DeepEqual(overview.Summary, nutrition.WeekDaySummary{Summary: wantSummary}) ||
			!reflect.DeepEqual(overview.Meals, wantProjected) || !reflect.DeepEqual(mcpOverview, overview) {
			t.Fatalf("food-day projection disagrees at cursor %d: REST %+v, MCP %+v, want summary %+v and meals %+v",
				cursor, overview, mcpOverview, wantSummary, wantProjected)
		}
	}

	const controlName = "Контрольный приём"
	control := decode[nutrition.Meal](t, send(http.MethodPost, "/v1/meals", "create-control-meal", mealBody(controlName, 100)), http.StatusCreated)
	assertMeal(t, control, controlName, 1, 100, 10000)
	t.Run("control", func(t *testing.T) { assertState(t, 1, 10000, control) })

	createdBatch := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, client, "record_meal_items", map[string]any{
		"items": []map[string]any{{"recording": map[string]any{
			"idempotency_key": createKey, "name": targetName, "date": day, "grams": 50, "protein_mg_per_100g": proteinPer100,
		}}},
	}))
	if len(createdBatch.Items) != 1 || createdBatch.Items[0].Status != "recorded" || createdBatch.Items[0].Recording == nil {
		t.Fatalf("expected one recorded item, got %+v", createdBatch.Items)
	}
	created := createdBatch.Items[0].Recording.Meal
	assertMeal(t, created, targetName, 1, 50, 5000)
	if created.ID == control.ID {
		t.Fatal("new meal replaced the control")
	}
	t.Run("created", func(t *testing.T) { assertState(t, 2, 15000, control, created) })
	replayed := decode[nutrition.Meal](t, send(http.MethodPost, "/v1/meals", createKey, mealBody(targetName, 50)), http.StatusCreated)
	if !reflect.DeepEqual(replayed, created) {
		t.Fatalf("REST create retry got %+v, want %+v", replayed, created)
	}
	t.Run("create_retry", func(t *testing.T) { assertState(t, 2, 15000, control, created) })

	mealPath := "/v1/meals/" + created.ID
	corrected := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion",
		correctionArguments(created.ID, 75, created.Revision, correctKey)))
	assertMeal(t, corrected, targetName, 2, 75, 7500)
	if corrected.ID != created.ID {
		t.Fatalf("correction changed meal ID from %s to %s", created.ID, corrected.ID)
	}
	t.Run("corrected", func(t *testing.T) { assertState(t, 3, 17500, control, corrected) })
	replayed = decode[nutrition.Meal](t, send(http.MethodPatch, mealPath+"/portion", correctKey, `{"grams":75,"revision":1}`), http.StatusOK)
	if !reflect.DeepEqual(replayed, corrected) {
		t.Fatalf("REST correction retry got %+v, want %+v", replayed, corrected)
	}
	t.Run("correction_retry", func(t *testing.T) { assertState(t, 3, 17500, control, corrected) })

	history := decode[[]nutrition.Meal](t, send(http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(history, []nutrition.Meal{created, corrected}) {
		t.Fatalf("expected exactly one correction in revision history, got %+v", history)
	}
	assertDeleted := func(t *testing.T) {
		t.Helper()
		expectStatus(t, send(http.MethodGet, mealPath, "", ""), http.StatusNotFound)
		missing := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": created.ID})
		if !missing.IsError || missing.StructuredContent != nil || len(missing.Content) != 1 {
			t.Fatalf("MCP still exposed the deleted meal: %+v", missing)
		}
		detail, ok := missing.Content[0].(*mcp.TextContent)
		if !ok || detail.Text != "meal_not_found" {
			t.Fatalf("MCP returned the wrong deletion result: %+v", missing)
		}
		assertState(t, 4, 10000, control)
	}
	expectStatus(t, send(http.MethodDelete, mealPath+"?revision=2", deleteKey, ""), http.StatusNoContent)
	t.Run("deleted", assertDeleted)
	expectStatus(t, send(http.MethodDelete, mealPath+"?revision=2", deleteKey, ""), http.StatusNoContent)
	t.Run("delete_retry", assertDeleted)

	changes := decode[nutrition.SyncPage](t, send(http.MethodGet, changesPath+"?after=1", "", ""), http.StatusOK)
	wantChanges := []nutrition.SyncChange{
		{Cursor: 2, Kind: "upsert", MealID: created.ID, Meal: &created},
		{Cursor: 3, Kind: "upsert", MealID: created.ID, Meal: &corrected},
		{Cursor: 4, Kind: "delete", MealID: created.ID},
	}
	if changes.Cursor != 4 || changes.HasMore || !reflect.DeepEqual(changes.Changes, wantChanges) {
		t.Fatalf("expected one create, correction and deletion for the target ID, got %+v", changes)
	}
}
