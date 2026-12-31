package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestStockCountLifecycle(t *testing.T) {
	type scenario struct {
		name                 string
		from, to, countShift time.Duration
		crosses, sameKey     bool
		initial, final       int64
	}
	for _, group := range []struct {
		name  string
		cases []scenario
	}{
		{"second_count", []scenario{
			{"before", 0, 0, -time.Microsecond, false, false, 220000, 170000},
			{"equal", 0, 0, 0, false, false, 320000, 320000},
			{"after", 0, 0, time.Microsecond, false, false, 320000, 320000},
		}},
		{"move_time", []scenario{
			{"before_after", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
			{"after_before", time.Microsecond, -time.Microsecond, 0, true, false, 220000, 320000},
			{"before_equal", -time.Microsecond, 0, 0, false, false, 320000, 320000},
			{"equal_after", 0, time.Microsecond, 0, true, false, 320000, 320000},
			{"within_before", -2 * time.Microsecond, -time.Microsecond, 0, false, false, 320000, 320000},
			{"within_after", time.Microsecond, 2 * time.Microsecond, 0, false, false, 220000, 220000},
		}},
		{"resolve", []scenario{
			{"before_after", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
			{"after_before", time.Microsecond, -time.Microsecond, 0, true, false, 220000, 320000},
			{"equal_after", 0, time.Microsecond, 0, true, false, 320000, 320000},
		}},
		{"delete", []scenario{
			{"delete_first", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
			{"refine_first", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
			{"concurrent", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
		}},
		{"race", []scenario{
			{"same_key", -time.Microsecond, time.Microsecond, 0, true, true, 320000, 320000},
			{"different_keys", -time.Microsecond, time.Microsecond, 0, true, false, 320000, 320000},
		}},
	} {
		t.Run(group.name, func(t *testing.T) {
			for _, scenario := range group.cases {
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
					openClient := func() *mcp.ClientSession {
						t.Helper()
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
						return client
					}
					client := openClient()
					var secondClient *mcp.ClientSession
					if group.name == "resolve" || group.name == "race" || group.name == "delete" {
						secondClient = openClient()
					}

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
					// Choose a fixed offset that places the synthetic event near local noon,
					// keeping both instants on one date even at UTC midnight.
					countedAt := lot.ReceivedAt.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
					offset := (12 - countedAt.Hour()) * 3600
					zone := time.FixedZone("synthetic", offset)
					secondAt := countedAt.Add(5 * time.Microsecond)
					consumedAt := secondAt.Add(scenario.from).In(zone)
					newAt := secondAt.Add(scenario.to).In(zone)
					secondAt = secondAt.Add(scenario.countShift)
					day := consumedAt.Format(time.DateOnly)
					if newAt.Format(time.DateOnly) != day {
						t.Fatal("fixture crossed local midnight")
					}
					if wait := time.Until(countedAt.Add(10 * time.Microsecond)); wait > 0 {
						time.Sleep(wait)
					}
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
								got := "<nil>"
								if amount != nil {
									got = *amount
								}
								t.Errorf("%s: %s=%s, expected %d; movements=%+v", step, label, got, want, explanation.Movements)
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
					assertStock("recorded with first count", 300000, 400000)
					// The second observation arrives after the meal was recorded, but its
					// event time is independently before, equal to, or after the meal.
					count = decode[nutrition.StockCount](t, request(rest, http.MethodPost, stockCountsPath, "",
						stockCountBody(name, 320000, "g", secondAt)), http.StatusCreated)
					assertStock("after second count", scenario.initial, 400000)

					var revision int64 = 1
					if group.name == "second_count" {
						correction := correctionArguments(meal.ID, 150, revision, "portion")
						updated := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", correction))
						revision = 2
						assertMeal("portion", 150, revision, revision)
						assertStock("portion", scenario.final, 350000)
						if retry := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", correction)); !reflect.DeepEqual(retry, updated) {
							t.Fatal("portion retry changed receipt")
						}
						assertStock("portion retry", scenario.final, 350000)
					} else {
						const operation = "correct-event-time"
						argsTime := map[string]any{"meal_id": meal.ID, "revision": 1, "idempotency_key": operation, "consumed_at": newAt.Format(time.RFC3339Nano)}
						corrected := decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, correctMealTimeTool, argsTime))
						if corrected.Meal.ID != meal.ID || corrected.Meal.Revision != 2 || corrected.Meal.ConsumedAt == nil || !corrected.Meal.ConsumedAt.Equal(newAt) || len(corrected.Components) != 1 {
							t.Fatalf("time correction: %+v", corrected)
						}
						status, raw := "completed", int64(400000)
						if scenario.crosses {
							status, raw = "pending", 500000
						}
						if corrected.Components[0].Status != status {
							t.Fatalf("debit state: %+v", corrected.Components[0])
						}
						consumedAt, revision = newAt, 2
						assertMeal("time corrected", 100, revision, revision)
						assertStock("time corrected", scenario.final, raw)
						body := fmt.Sprintf(`{"revision":1,"consumed_at":%q}`, newAt.Format(time.RFC3339Nano))
						if retry := decode[mcpComponentStockMealResult](t, request(rest, http.MethodPatch, path+"/time", operation, body), http.StatusOK); !reflect.DeepEqual(retry, corrected) {
							t.Fatal("time retry changed receipt")
						}
						if group.name == "resolve" || group.name == "race" || group.name == "delete" {
							portionArgs := correctionArguments(meal.ID, 150, 2, "pending-portion")
							portion := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", portionArgs))
							assertMeal("pending portion", 150, 3, 3)
							assertStock("pending portion", 320000, 500000)
							refineArgs := map[string]any{"meal_id": meal.ID, "revision": 3, "product_id": product.ID, "grams": 150, "idempotency_key": "resolve-pending", "stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "150000", "quantity_unit": "g", "consumed_at": newAt.Format(time.RFC3339Nano)}}
							debitPath := path + "/stock-debit"
							expectMealStockDebit(t, request(rest, http.MethodGet, debitPath, "", ""), nutrition.StockDebitState{Status: "pending", Reason: "lot_unknown"})
							var pending int
							if err := pool.QueryRow(ctx, `SELECT count(*) FROM meal_pending_stock_debits WHERE account_id=$1 AND meal_id=$2 AND reason='lot_unknown'`, owner, meal.ID).Scan(&pending); err != nil || pending != 1 {
								t.Fatalf("pending: %d %v", pending, err)
							}
							if group.name == "delete" {
								wantRevisions := deleteStockCountRace(t, rest, client, secondClient, scenario.name, path, refineArgs, assertStock, assertMeal, func() {
									var active int
									if err := pool.QueryRow(ctx, `SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, owner, meal.ID).Scan(&active); err != nil || active != 1 {
										t.Fatalf("active debits %d: %v", active, err)
									}
								})
								snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
								summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
								var active, revisions, debits int
								if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL), (SELECT count(*) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2), (SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2)`, owner, meal.ID).Scan(&active, &revisions, &debits); err != nil {
									t.Fatal(err)
								}
								if len(snapshot.Meals) != 0 || summary.MealCount != 0 || active != 0 || snapshot.Cursor != int64(revisions+1) || revisions != wantRevisions || debits != wantRevisions-2 {
									t.Fatalf("final state: %+v %+v active=%d revisions=%d", snapshot, summary, active, revisions)
								}
								return
							}
							var resolved refinedStockMeal
							winningArgs := refineArgs
							if group.name == "race" {
								resolved, winningArgs = raceStockCountRefinement(t, client, secondClient, refineArgs, scenario.sameKey)
							} else {
								resolved = decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, "refine_stock_meal", refineArgs))
							}
							if resolved.Meal.ID != meal.ID || resolved.Meal.Revision != 4 || resolved.Meal.Grams != 150 || resolved.StockDebit.Status != "completed" || resolved.StockDebit.Debit == nil || resolved.StockDebit.Debit.LotID != lot.ID || resolved.StockDebit.Debit.QuantityMilli != "150000" {
								t.Fatalf("resolution: %+v", resolved)
							}
							expectMealStockDebit(t, request(rest, http.MethodGet, debitPath, "", ""), nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 150000, QuantityUnit: "g"}})
							if err := pool.QueryRow(ctx, `SELECT count(*) FROM meal_pending_stock_debits WHERE account_id=$1 AND meal_id=$2 AND reason='lot_unknown'`, owner, meal.ID).Scan(&pending); err != nil || pending != 1 {
								t.Fatalf("retained pending marker: %d %v", pending, err)
							}
							var active int
							if err := pool.QueryRow(ctx, `SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, owner, meal.ID).Scan(&active); err != nil || active != 1 {
								t.Fatalf("active debits %d: %v", active, err)
							}
							want := int64(320000)
							if scenario.to > 0 {
								want = 170000
							}
							revision = 4
							assertMeal("resolved", 150, revision, revision)
							assertStock("resolved", want, 350000)
							if retry := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, secondClient, "refine_stock_meal", winningArgs)); !reflect.DeepEqual(retry, resolved) {
								t.Fatal("refine retry changed receipt")
							}
							if retry := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", portionArgs)); !reflect.DeepEqual(retry, portion) {
								t.Fatal("portion retry changed receipt")
							}
							if retry := decode[mcpComponentStockMealResult](t, request(rest, http.MethodPatch, path+"/time", operation, body), http.StatusOK); !reflect.DeepEqual(retry, corrected) {
								t.Fatal("old time retry changed receipt")
							}
							assertMeal("retries", 150, revision, revision)
							assertStock("retries", want, 350000)
						}
					}
					if retry := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", args)); !reflect.DeepEqual(retry, recordResult) {
						t.Fatal("creation retry changed receipt")
					}
					deletePath := fmt.Sprintf("%s?revision=%d", path, revision)
					for range 2 {
						expectStatus(t, request(rest, http.MethodDelete, deletePath, "count-delete", ""), http.StatusNoContent)
					}
					assertStock("deleted", 320000, 500000)
					snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
					summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
					if snapshot.Cursor != revision+1 || len(snapshot.Meals) != 0 || summary.MealCount != 0 {
						t.Fatalf("delete state: %+v / %+v", snapshot, summary)
					}
					var debits, active, revisions int
					if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2), (SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL), (SELECT count(*) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2)`, owner, meal.ID).Scan(&debits, &active, &revisions); err != nil {
						t.Fatal(err)
					}
					wantDebits := 1
					if group.name == "resolve" || group.name == "race" {
						wantDebits = 2
					}
					if debits != wantDebits || active != 0 || revisions != int(revision) {
						t.Fatalf("history: debits=%d active=%d revisions=%d", debits, active, revisions)
					}
				})
			}
		})
	}
}

func raceStockCountRefinement(t *testing.T, client, secondClient *mcp.ClientSession, refineArgs map[string]any, sameKey bool) (refinedStockMeal, map[string]any) {
	t.Helper()
	other := copyMCPArguments(refineArgs)
	if !sameKey {
		other["idempotency_key"] = "resolve-other"
	}
	type reply struct {
		result *mcp.CallToolResult
		err    error
		args   map[string]any
	}
	start := make(chan struct{})
	replies := make(chan reply, 2)
	for i, session := range []*mcp.ClientSession{client, secondClient} {
		arguments := refineArgs
		if i == 1 {
			arguments = other
		}
		go func(session *mcp.ClientSession, arguments map[string]any) {
			<-start
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "refine_stock_meal", Arguments: arguments})
			replies <- reply{result, err, arguments}
		}(session, arguments)
	}
	close(start)
	a, b := <-replies, <-replies
	if a.err != nil || b.err != nil {
		t.Fatalf("concurrent calls: %v / %v", a.err, b.err)
	}
	winner, loser := a, b
	if a.result.IsError {
		winner, loser = b, a
	}
	if winner.result.IsError {
		t.Fatal("both refinements failed")
	}
	resolved := decodeStockMealTool[refinedStockMeal](t, winner.result)
	if sameKey {
		if loser.result.IsError || !reflect.DeepEqual(decodeStockMealTool[refinedStockMeal](t, loser.result), resolved) {
			t.Fatal("same-key results differ")
		}
	} else {
		expectMCPToolError(t, loser.result, apiError{Code: "revision_conflict", Current: &resolved.Meal})
	}
	return resolved, winner.args
}

func deleteStockCountRace(t *testing.T, rest http.Handler, client, second *mcp.ClientSession, order, path string, args map[string]any, stock func(string, int64, int64), meal func(string, int, int64, int64), assertActive func()) int {
	t.Helper()
	type outcome struct {
		deletion   *httptest.ResponseRecorder
		refinement *mcp.CallToolResult
		err        error
	}
	deletePath := path + "?revision=3"
	del := func() outcome {
		return outcome{deletion: request(rest, http.MethodDelete, deletePath, "race-delete", "")}
	}
	refine := func() outcome {
		result, err := second.CallTool(t.Context(), &mcp.CallToolParams{Name: "refine_stock_meal", Arguments: args})
		return outcome{refinement: result, err: err}
	}
	var d, r outcome
	switch order {
	case "delete_first":
		d = del()
		r = refine()
	case "refine_first":
		r = refine()
		d = del()
	default:
		start := make(chan struct{})
		dc, rc := make(chan outcome, 1), make(chan outcome, 1)
		go func() { <-start; dc <- del() }()
		go func() { <-start; rc <- refine() }()
		close(start)
		d, r = <-dc, <-rc
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	deletedFirst := d.deletion.Code == http.StatusNoContent
	if order == "delete_first" && !deletedFirst || order == "refine_first" && deletedFirst {
		t.Fatalf("wrong winner: %s", order)
	}
	if deletedFirst {
		expectMCPToolError(t, r.refinement, apiError{Code: "meal_not_found"})
		expectStatus(t, request(rest, http.MethodDelete, deletePath, "race-delete", ""), http.StatusNoContent)
		expectMCPToolError(t, callMCPTool(t, client, "refine_stock_meal", args), apiError{Code: "meal_not_found"})
	} else {
		if r.refinement.IsError {
			t.Fatalf("both operations failed: %s / %+v", d.deletion.Body, r.refinement)
		}
		resolved := decodeStockMealTool[refinedStockMeal](t, r.refinement)
		if resolved.Meal.Revision != 4 || resolved.StockDebit.Status != "completed" {
			t.Fatalf("refinement: %+v", resolved)
		}
		for _, response := range []*httptest.ResponseRecorder{d.deletion, request(rest, http.MethodDelete, deletePath, "race-delete", "")} {
			conflict := decode[apiError](t, response, http.StatusConflict)
			if conflict.Code != "revision_conflict" || !reflect.DeepEqual(conflict.Current, &resolved.Meal) {
				t.Fatalf("conflict: %+v", conflict)
			}
		}
		if retry := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, "refine_stock_meal", args)); !reflect.DeepEqual(retry, resolved) {
			t.Fatal("refine retry changed")
		}
		assertActive()
		stock("resolved", 170000, 350000)
		meal("resolved", 150, 4, 4)
		for range 2 {
			expectStatus(t, request(rest, http.MethodDelete, path+"?revision=4", "final-delete", ""), http.StatusNoContent)
		}
	}
	stock("deleted", 320000, 500000)
	expectStatus(t, request(rest, http.MethodGet, path, "", ""), http.StatusNotFound)
	if deletedFirst {
		return 3
	}
	return 4
}
