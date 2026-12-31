package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestStockConsumptionTimeAgainstCount(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		offset time.Duration
		want   [4]int64
	}{
		{"consumed_before_count", -time.Microsecond, [4]int64{400000, 400000, 400000, 400000}},
		{"consumed_at_count", 0, [4]int64{400000, 400000, 400000, 400000}},
		{"consumed_after_count", time.Microsecond, [4]int64{300000, 250000, 250000, 400000}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			store, pool := openStore(t, testDatabase(t))
			rest := NewHandler(store, testSessions{account: owner})
			const resource, issuer = "https://mcp.example.test/mcp", "https://auth.example.test/realms/count"
			binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "linked-count-probe", Resource: resource}
			if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)", issuer, owner); err != nil {
				t.Fatal(err)
			}
			grants := mcpauth.NewGrantStore(pool)
			scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
			if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
				t.Fatal(err)
			}
			handler, err := NewOAuthMCPHandler(store, resource, issuer, oauthReadTestVerifier{
				"count-token": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes},
			}, grants)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			client, err := mealMCPClient(ctx, server.URL+"/mcp", "count-token")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })

			const name = "Тестовая крупа"
			product, err := store.CreateProduct(ctx, owner, name)
			if err != nil {
				t.Fatal(err)
			}
			_, err = store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
				SourceURL: "https://example.test/label",
				Nutrients: []nutrition.ProductNutrientInput{{
					NutrientCode: "protein", Unit: "g", AmountMilli: new(int64(12000)), BasisMilli: 100000, BasisUnit: "g",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			lot, created, err := store.ReceiveManualStockLot(ctx, owner, "count-purchase", nutrition.CreateManualStockLot{
				ProductID: product.ID, PurchasedAt: time.Now().UTC().Add(-time.Hour), QuantityMilli: 500000, QuantityUnit: "g",
			})
			if err != nil || !created {
				t.Fatalf("lot was not created: %+v, %v", lot, err)
			}
			// Count is generated after receiving the lot; its microsecond precision
			// matches PostgreSQL. All operations run after the observation is recorded.
			countedAt := time.Now().UTC().Truncate(time.Microsecond)
			consumedAt := countedAt.Add(scenario.offset)
			day := consumedAt.Format(time.DateOnly)
			count := decode[nutrition.StockCount](t, request(rest, http.MethodPost, stockCountsPath, "",
				stockCountBody(name, 400000, "g", countedAt)), http.StatusCreated)
			assertStock := func(step string, want, rawLot int64) {
				t.Helper()
				explanation := decodeStockMealTool[nutrition.StockBalanceExplanation](t, callMCPTool(t, client, "explain_current_stock",
					map[string]any{"name": name, "quantity_unit": "g"}))
				current := decode[nutrition.CurrentInventory](t, request(rest, http.MethodGet,
					currentInventoryPath(name, "g"), "", ""), http.StatusOK)
				if explanation.LastCount == nil || *explanation.LastCount != nutrition.StockCountObservation(count) ||
					current.LastCount == nil || *current.LastCount != count {
					t.Errorf("%s: physical count changed", step)
				}
				stringQuantity := func(value *int64) *string {
					if value == nil {
						return nil
					}
					return new(strconv.FormatInt(*value, 10))
				}
				if explanation.Status != current.Status ||
					!reflect.DeepEqual(explanation.MinQuantityMilli, stringQuantity(current.MinQuantityMilli)) ||
					!reflect.DeepEqual(explanation.MaxQuantityMilli, stringQuantity(current.MaxQuantityMilli)) ||
					!reflect.DeepEqual(explanation.RecipeAvailableMilli, stringQuantity(current.RecipeAvailableMilli)) {
					t.Errorf("%s: REST and MCP disagree", step)
				}
				for label, amount := range map[string]*string{
					"minimum": explanation.MinQuantityMilli, "maximum": explanation.MaxQuantityMilli,
					"recipe available": explanation.RecipeAvailableMilli,
				} {
					if amount == nil || *amount != strconv.FormatInt(want, 10) {
						t.Errorf("%s: %s=%v, expected %d; movements=%+v", step, label, amount, want, explanation.Movements)
					}
				}
				expectStockBalance(t, rest, lot.ID, rawLot)
			}
			assertStock("initial physical count", 400000, 500000)

			args := map[string]any{
				"idempotency_key": "count-meal", "name": name, "date": day,
				"grams": 100, "product_id": product.ID, "consumed_at": consumedAt.Format(time.RFC3339Nano),
				"stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "100000", "quantity_unit": "g"},
			}
			recordResult := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args))
			meal := recordResult.Meal
			path := "/v1/meals/" + meal.ID
			if recordResult.StockDebit.Status != "completed" || recordResult.StockDebit.Debit == nil ||
				recordResult.StockDebit.Debit.LotID != lot.ID || recordResult.StockDebit.Debit.QuantityMilli != "100000" {
				t.Fatalf("unexpected creation receipt: %+v", recordResult)
			}
			assertMeal := func(step string, grams int, revision, cursor int64) {
				t.Helper()
				current := decodeStockMealTool[getMealResult](t, callMCPTool(t, client, "get_meal", map[string]any{"meal_id": meal.ID})).Meal
				restMeal := decode[nutrition.Meal](t, request(rest, http.MethodGet, path, "", ""), http.StatusOK)
				revisions := decode[[]nutrition.Meal](t, request(rest, http.MethodGet, path+"/revisions", "", ""), http.StatusOK)
				snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
				if !reflect.DeepEqual(restMeal, current) || current.ID != meal.ID || current.Revision != revision ||
					current.Grams != grams || current.Date != day || current.ConsumedAt == nil || !current.ConsumedAt.Equal(consumedAt) ||
					len(revisions) != int(revision) || !reflect.DeepEqual(revisions[len(revisions)-1], current) ||
					snapshot.Cursor != cursor || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{current}) {
					t.Fatalf("%s: unexpected meal/history/snapshot = %+v / %+v / %+v", step, current, revisions, snapshot)
				}
				summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
				if summary.MealCount != 1 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != int64(grams*120) {
					t.Errorf("%s: wrong daily total: %+v", step, summary)
				}
			}
			assertMeal("recorded", 100, 1, 1)
			assertStock("recorded", scenario.want[0], 400000)

			correction := correctionArguments(meal.ID, 150, 1, "count-correction")
			corrected := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", correction))
			assertMeal("corrected", 150, 2, 2)
			assertStock("corrected", scenario.want[1], 350000)
			if replay := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", correction)); !reflect.DeepEqual(replay, corrected) {
				t.Error("exact correction retry changed its receipt")
			}
			if replay := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args)); !reflect.DeepEqual(replay, recordResult) {
				t.Error("exact creation retry changed its receipt")
			}
			assertMeal("replayed", 150, 2, 2)
			assertStock("replayed", scenario.want[2], 350000)

			deletePath := fmt.Sprintf("%s?revision=%d", path, corrected.Revision)
			expectStatus(t, request(rest, http.MethodDelete, deletePath, "count-delete", ""), http.StatusNoContent)
			expectStatus(t, request(rest, http.MethodDelete, deletePath, "count-delete", ""), http.StatusNoContent)
			assertStock("deleted and replayed", scenario.want[3], 500000)
			summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
			snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
			if summary.MealCount != 0 || summary.ProteinCount != 0 || snapshot.Cursor != 3 || len(snapshot.Meals) != 0 {
				t.Errorf("deletion and replay left food history active: summary=%+v snapshot=%+v", summary, snapshot)
			}
			var debits, activeDebits, revisions int
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2),
				(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL),
				(SELECT count(*) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2)`, owner, meal.ID).
				Scan(&debits, &activeDebits, &revisions); err != nil {
				t.Fatal(err)
			}
			if debits != 1 || activeDebits != 0 || revisions != 2 {
				t.Errorf("deletion lost or duplicated debit/revision history")
			}

			// A date without an event time cannot decide which side of the count
			// the debit belongs to. Refinement must leave it explicitly pending.
			if scenario.name == "consumed_at_count" {
				body := fmt.Sprintf(`{"name":%q,"date":%q,"grams":100}`, name, day)
				untimed := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", "untimed-create", body), http.StatusCreated)
				args := map[string]any{
					"meal_id": untimed.ID, "revision": untimed.Revision, "product_id": product.ID,
					"idempotency_key": "untimed-refine", "grams": 100,
					"stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "100000", "quantity_unit": "g"},
				}
				pending := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, "refine_stock_meal", args))
				if pending.Meal.ID != untimed.ID || pending.StockDebit.Status != "pending" || pending.StockDebit.Reason != "timing_unknown" || pending.TimeCount == nil || pending.TimeCount.CountID != count.ID {
					t.Fatalf("untimed debit should require clarification: %+v", pending)
				}
				if replay := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, "refine_stock_meal", args)); !reflect.DeepEqual(replay, pending) {
					t.Fatal("untimed replay changed result")
				}
				assertStock("untimed pending", 400000, 500000)
				expectStatus(t, request(rest, http.MethodDelete, fmt.Sprintf("/v1/meals/%s?revision=%d", untimed.ID, pending.Meal.Revision), "untimed-delete", ""), http.StatusNoContent)
				assertStock("untimed deleted", 400000, 500000)
			}
		})
	}
}
