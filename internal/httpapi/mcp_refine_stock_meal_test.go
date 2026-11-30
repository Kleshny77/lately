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

func TestRefineRecordedStockMealThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const tool = "refine_stock_meal"
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const day = "2026-11-28"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "refine-stock", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	mcpHandler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rest := NewHandler(store, testSessions{account: owner})

	for _, spec := range []struct {
		name                string
		position            string
		withCount           bool
		countBeforeRegister bool
		deferTiming         bool
		confirmAtTime       bool
		wantStock           int64
	}{
		{name: "Лес", wantStock: 2000},
		{name: "Поле", position: "before", withCount: true, countBeforeRegister: true, wantStock: 3000},
		{name: "Река", position: "after", withCount: true, deferTiming: true, wantStock: 2000},
		{name: "Гора", position: "after", withCount: true, countBeforeRegister: true, confirmAtTime: true, wantStock: 2000},
	} {
		t.Run(spec.name, func(t *testing.T) {
			name := "Тестовый йогурт " + spec.name
			item, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{
				Name: name,
				Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
					Brand: spec.name, Name: "Тестовый йогурт", PackageQuantityMilli: 180000, PackageUnit: "g",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			decode[productCompositionResponse](t, request(rest, http.MethodPost,
				"/v1/products/"+item.ID+"/composition-versions", item.ID+"-label", confirmationBody), http.StatusCreated)
			recordCount := func(at time.Time) *nutrition.StockCount {
				t.Helper()
				return new(decode[nutrition.StockCount](t, request(rest, http.MethodPost, stockCountsPath, "",
					stockCountBody(name, 3000, "piece", at)), http.StatusCreated))
			}
			var count *nutrition.StockCount
			if spec.countBeforeRegister {
				count = recordCount(time.Now().Add(-30 * time.Minute))
			}
			lot, created, err := store.ReceiveManualStockLot(ctx, owner, item.ID+"-lot", nutrition.CreateManualStockLot{
				ProductID: item.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: 3000, QuantityUnit: "piece",
			})
			if err != nil || !created {
				t.Fatalf("lot fixture: %+v, %v", lot, err)
			}
			if spec.withCount && count == nil {
				count = recordCount(lot.ReceivedAt)
			}
			meal := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", item.ID+"-meal",
				fmt.Sprintf(`{"name":"Йогурт","date":%q,"grams":100,"protein_mg_per_100g":5000}`, day)), http.StatusCreated)
			originalPath := "/v1/meals/" + meal.ID
			public := decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{
				"query": name,
			}))
			candidates := public.Candidates
			if spec.withCount {
				if len(public.Candidates) != 0 || len(public.HistoricalLots) != 0 {
					t.Fatalf("regular stock lookup exposed historical lots: %+v", public)
				}
				withHistory := decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{
					"query": name, "include_historical_lots": true,
				}))
				if len(withHistory.CountObservations) != 1 || withHistory.CountObservations[0].CountID != count.ID || len(withHistory.Candidates) != 0 {
					t.Fatalf("missing dated count or invalid current candidates: %+v", withHistory)
				}
				candidates = withHistory.HistoricalLots
			}
			if len(candidates) != 1 || len(candidates[0].Lots) != 1 || candidates[0].Lots[0].LotID != lot.ID {
				t.Fatalf("fixture lot not discoverable: %+v", candidates)
			}
			debit := map[string]any{"lot_id": candidates[0].Lots[0].LotID, "quantity_milli": "1000", "quantity_unit": "piece"}
			args := map[string]any{
				"meal_id": meal.ID, "revision": meal.Revision, "product_id": candidates[0].ProductID,
				"idempotency_key": item.ID + "-refine", "grams": 180, "stock_debit": debit,
			}
			if spec.withCount && !spec.deferTiming {
				if spec.confirmAtTime {
					debit["consumed_at"] = count.CountedAt.Add(15 * time.Minute).Format(time.RFC3339Nano)
				} else {
					debit["count_id"], debit["position"] = count.ID, spec.position
				}
			}
			result := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, tool, args))
			if result.Meal.ID != meal.ID || result.Meal.Date != day || !result.Meal.RecordedAt.Equal(meal.RecordedAt) ||
				result.Meal.ProductID == nil || *result.Meal.ProductID != item.ID ||
				result.Meal.Grams != 180 || result.Meal.ProteinMg == nil || *result.Meal.ProteinMg != 21600 {
				t.Fatalf("the existing estimate was not corrected: %+v", result.Meal)
			}

			stockPath := currentInventoryPath(name, "piece")
			if spec.deferTiming {
				if result.StockDebit.Status != "pending" || result.StockDebit.Reason != "timing_unknown" || result.TimeCount == nil ||
					result.TimeCount.CountID != count.ID || result.TimeCount.QuantityMilli != "3000" {
					t.Fatalf("expected a pending debit with its count: %+v", result)
				}
				expectStockBalance(t, rest, lot.ID, 3000)
				expectCurrentInventory(t, request(rest, http.MethodGet, stockPath, "", ""),
					"confirmed", new(int64(3000)), new(int64(3000)), new(int64(3000)), count)
				expectStockError(t, request(rest, http.MethodPut, originalPath+"/stock-debit", "", completeDebitBody(lot.ID, 1000, "piece")),
					http.StatusConflict, "stock_timing_confirmation_required", "")
				confirmed := copyMCPArguments(args)
				confirmed["idempotency_key"] = item.ID + "-confirm-time"
				confirmed["revision"] = result.Meal.Revision
				knownDebit := copyMCPArguments(debit)
				knownDebit["count_id"], knownDebit["position"] = result.TimeCount.CountID, spec.position
				confirmed["stock_debit"] = knownDebit
				later := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, tool, confirmed))
				if later.Meal.ID != meal.ID || later.StockDebit.Status != "completed" {
					t.Fatalf("confirming the chronology should finalize the same meal: %+v", later)
				}
			} else if result.StockDebit.Status != "completed" {
				t.Fatalf("known debit should be recorded: %+v", result)
			}
			replay := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, tool, args))
			if !reflect.DeepEqual(replay, result) {
				t.Fatalf("replayed receipt changed: %+v, want %+v", replay, result)
			}
			expectStockBalance(t, rest, lot.ID, 2000)
			status := "calculated"
			if spec.position == "before" {
				status = "confirmed"
			}
			expectCurrentInventory(t, request(rest, http.MethodGet, stockPath, "", ""),
				status, &spec.wantStock, &spec.wantStock, &spec.wantStock, count)
		})
	}

	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeInventoryWrite}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, client, tool, map[string]any{})
	var meals, debits int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM meals WHERE account_id=$1),
		(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND restored_at IS NULL)`, owner).Scan(&meals, &debits); err != nil ||
		meals != 4 || debits != 4 {
		t.Fatalf("expected one meal and one stock debit per scenario, got %d and %d: %v", meals, debits, err)
	}
}
