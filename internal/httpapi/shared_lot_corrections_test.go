package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestSharedLotCorrections(t *testing.T) {
	for _, order := range []string{"mcp_first", "rest_first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			store, pool := openStore(t, testDatabase(t))
			rest := NewHandler(store, testSessions{account: owner})
			const resource, issuer = "https://mcp.example.test/mcp", "https://auth.example.test/realms/shared-lot"
			binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "shared-lot", Resource: resource}
			if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer,subject,account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
				t.Fatal(err)
			}
			grants := mcpauth.NewGrantStore(pool)
			scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
			if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
				t.Fatal(err)
			}
			handler, err := NewOAuthMCPHandler(store, resource, issuer, oauthReadTestVerifier{
				"test": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes},
			}, grants)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			client, err := mealMCPClient(ctx, server.URL+"/mcp", "test")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			product, err := store.CreateProduct(ctx, owner, "Вымышленная крупа")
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
			lot, created, err := store.ReceiveManualStockLot(ctx, owner, "purchase", nutrition.CreateManualStockLot{
				ProductID: product.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: 300000, QuantityUnit: "g",
			})
			if err != nil || !created {
				t.Fatalf("lot: %+v %v", lot, err)
			}
			day := "2026-11-24"
			record := func(key string) nutrition.Meal {
				r := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", map[string]any{
					"idempotency_key": key, "name": product.Name, "date": day, "grams": 100, "product_id": product.ID,
					"stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "100000", "quantity_unit": "g"},
				}))
				if r.StockDebit.Status != "completed" {
					t.Fatalf("debit: %+v", r)
				}
				return r.Meal
			}
			one, two := record("meal-one"), record("meal-two")
			if one.ID == two.ID {
				t.Fatal("duplicate meal ID")
			}
			expectStockBalance(t, rest, lot.ID, 100000)
			args := correctionArguments(one.ID, 200, 1, "mcp-grow")
			body := `{"revision":1,"grams":200}`
			pathTwo := "/v1/meals/" + two.ID + "/portion"
			type mcpReply struct {
				result *mcp.CallToolResult
				err    error
			}
			doMCP := func() mcpReply {
				r, e := client.CallTool(ctx, &mcp.CallToolParams{Name: "correct_meal_portion", Arguments: args})
				return mcpReply{r, e}
			}
			doREST := func() *httptest.ResponseRecorder { return request(rest, http.MethodPatch, pathTwo, "rest-grow", body) }
			var m mcpReply
			var r *httptest.ResponseRecorder
			switch order {
			case "mcp_first":
				m = doMCP()
				r = doREST()
			case "rest_first":
				r = doREST()
				m = doMCP()
			default:
				start := make(chan struct{})
				mc := make(chan mcpReply, 1)
				rc := make(chan *httptest.ResponseRecorder, 1)
				go func() { <-start; mc <- doMCP() }()
				go func() { <-start; rc <- doREST() }()
				close(start)
				m, r = <-mc, <-rc
			}
			if m.err != nil {
				t.Fatal(m.err)
			}
			mcpWon := !m.result.IsError
			if order == "mcp_first" && !mcpWon || order == "rest_first" && mcpWon {
				t.Fatal("wrong sequential winner")
			}
			if mcpWon {
				expectStockError(t, r, http.StatusConflict, "insufficient_stock", "")
				decodeStockMealTool[nutrition.Meal](t, m.result)
			} else {
				expectStatus(t, r, http.StatusOK)
				expectMCPToolError(t, m.result, apiError{Code: "insufficient_stock"})
			}
			checkPersisted := func(mealID string, expectedRevisions int64, expectedActive int, expectedQuantity int64) {
				t.Helper()
				var revisions int64
				var totalDebits, activeDebits, lotDebits int
				var activeQuantity int64
				if err := pool.QueryRow(ctx, `SELECT
					(SELECT count(*) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2),
					count(*), count(*) FILTER (WHERE restored_at IS NULL), count(*) FILTER (WHERE lot_id=$3),
					COALESCE(sum(quantity_milli) FILTER (WHERE restored_at IS NULL), 0)
					FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2`,
					owner, mealID, lot.ID).Scan(&revisions, &totalDebits, &activeDebits, &lotDebits, &activeQuantity); err != nil {
					t.Fatal(err)
				}
				if revisions != expectedRevisions || totalDebits != 1 || lotDebits != 1 || activeDebits != expectedActive || activeQuantity != expectedQuantity {
					t.Fatalf("meal %s: persisted revisions=%d debits=%d lot_debits=%d active=%d quantity=%d, want revisions=%d debits=1 active=%d quantity=%d",
						mealID, revisions, totalDebits, lotDebits, activeDebits, activeQuantity, expectedRevisions, expectedActive, expectedQuantity)
				}
			}
			check := func(g1, g2 int, rev1, rev2 int64, balance int64) {
				t.Helper()
				for i, expected := range []struct {
					meal  nutrition.Meal
					grams int
					rev   int64
				}{{one, g1, rev1}, {two, g2, rev2}} {
					got := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+expected.meal.ID, "", ""), http.StatusOK)
					if got.ID != expected.meal.ID || got.Grams != expected.grams || got.Revision != expected.rev {
						t.Fatalf("meal %d: %+v", i, got)
					}
					checkPersisted(expected.meal.ID, expected.rev, 1, int64(expected.grams)*1000)
				}
				summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
				if summary.MealCount != 2 || summary.KnownProtein == nil || *summary.KnownProtein != int64((g1+g2)*120) {
					t.Fatalf("summary: %+v", summary)
				}
				expectStockBalance(t, rest, lot.ID, balance)
			}
			if mcpWon {
				check(200, 100, 2, 1, 0)
				if got := callMCPTool(t, client, "correct_meal_portion", args); got.IsError || !reflect.DeepEqual(got.StructuredContent, m.result.StructuredContent) {
					t.Fatal("winner replay differs")
				}
			} else {
				check(100, 200, 1, 2, 0)
				repeat := doREST()
				if repeat.Code != r.Code || repeat.Body.String() != r.Body.String() {
					t.Fatal("winner replay differs")
				}
			}
			winner := one
			if mcpWon {
				check(200, 100, 2, 1, 0)
			} else {
				winner = two
				check(100, 200, 1, 2, 0)
			}
			shrink := correctionArguments(winner.ID, 100, 2, "shrink")
			decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, "correct_meal_portion", shrink))
			if mcpWon {
				check(100, 100, 3, 1, 100000)
			} else {
				check(100, 100, 1, 3, 100000)
			}
			// Replaying the earlier winning command returns its receipt without
			// undoing the later shrink.
			if mcpWon {
				if replay := callMCPTool(t, client, "correct_meal_portion", args); replay.IsError || !reflect.DeepEqual(replay.StructuredContent, m.result.StructuredContent) {
					t.Fatal("old MCP receipt changed")
				}
				check(100, 100, 3, 1, 100000)
				retry := doREST()
				expectStatus(t, retry, http.StatusOK)
				again := doREST()
				if again.Code != retry.Code || again.Body.String() != retry.Body.String() {
					t.Fatal("retried REST receipt changed")
				}
				check(100, 200, 3, 2, 0)
			} else {
				if replay := doREST(); replay.Code != r.Code || replay.Body.String() != r.Body.String() {
					t.Fatal("old REST receipt changed")
				}
				check(100, 100, 1, 3, 100000)
				retry := callMCPTool(t, client, "correct_meal_portion", args)
				if retry.IsError {
					t.Fatalf("MCP retry failed: %+v", retry)
				}
				again := callMCPTool(t, client, "correct_meal_portion", args)
				if again.IsError || !reflect.DeepEqual(again.StructuredContent, retry.StructuredContent) {
					t.Fatal("retried MCP receipt changed")
				}
				check(200, 100, 2, 3, 0)
			}
			for _, meal := range []nutrition.Meal{one, two} {
				current := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+meal.ID, "", ""), http.StatusOK)
				deletePath := fmt.Sprintf("/v1/meals/%s?revision=%d", meal.ID, current.Revision)
				expectStatus(t, request(rest, http.MethodDelete, deletePath, "delete-"+meal.ID, ""), http.StatusNoContent)
				expectStatus(t, request(rest, http.MethodDelete, deletePath, "delete-"+meal.ID, ""), http.StatusNoContent)
				checkPersisted(meal.ID, current.Revision, 0, 0)
			}
			if mcpWon {
				checkPersisted(one.ID, 3, 0, 0)
				checkPersisted(two.ID, 2, 0, 0)
			} else {
				checkPersisted(one.ID, 2, 0, 0)
				checkPersisted(two.ID, 3, 0, 0)
			}
			expectStockBalance(t, rest, lot.ID, 300000)
			summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
			if summary.MealCount != 0 {
				t.Fatalf("remaining meals: %+v", summary)
			}
		})
	}
}
