package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestWeightLotFollowsLinkedPortion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		debit  int64
		linked bool
	}{
		{"matching debit", 180000, true},
		{"independent debit", 100000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, pool := openStore(t, testDatabase(t))
			handler := NewHandler(store, testSessions{account: owner})
			receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
				FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "123", FD: "456", FP: "789"},
				PurchasedAt:    time.Now().Add(-time.Hour),
				Items:          []nutrition.ReceiptItem{{Name: "Вымышленный продукт", QuantityMilli: 500000, QuantityUnit: "g"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
			created := request(handler, http.MethodPost, "/v1/meals", "create", stockMealBody(lot.ID, tc.debit, "g"))
			meal := decode[nutrition.Meal](t, created, http.StatusCreated)
			path := "/v1/meals/" + meal.ID
			expectStockBalance(t, handler, lot.ID, 500000-tc.debit)
			replay := request(handler, http.MethodPost, "/v1/meals", "create", stockMealBody(lot.ID, tc.debit, "g"))
			expectStatus(t, replay, http.StatusCreated)
			if replay.Body.String() != created.Body.String() {
				t.Fatal("create replay changed receipt")
			}

			patch := func(revision, grams int, key string) *nutrition.Meal {
				t.Helper()
				body := fmt.Sprintf(`{"revision":%d,"grams":%d}`, revision, grams)
				response := request(handler, http.MethodPatch, path+"/portion", key, body)
				updated := decode[nutrition.Meal](t, response, http.StatusOK)
				repeat := request(handler, http.MethodPatch, path+"/portion", key, body)
				expectStatus(t, repeat, http.StatusOK)
				if repeat.Body.String() != response.Body.String() {
					t.Fatal("patch replay changed receipt")
				}
				if updated.ID != meal.ID || updated.Grams != grams || updated.Revision != int64(revision+1) {
					t.Fatalf("unexpected meal: %+v", updated)
				}
				return &updated
			}
			patch(1, 250, "grow")
			want := int64(500000 - tc.debit)
			if tc.linked {
				want = 250000
			}
			expectStockBalance(t, handler, lot.ID, want)
			// For an independent 100 g debit, the portion now coincidentally equals the debit.
			patch(2, 100, "shrink")
			if tc.linked {
				want = 400000
			}
			expectStockBalance(t, handler, lot.ID, want)
			patch(3, 150, "after-equality")
			if tc.linked {
				want = 350000
			}
			expectStockBalance(t, handler, lot.ID, want)
			if tc.linked {
				var beforeRevisions, beforeChanges, beforeCursor int
				err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM meal_revisions WHERE meal_id=$1), (SELECT count(*) FROM meal_changes WHERE account_id=$2), (SELECT sync_cursor FROM accounts WHERE id=$2)`, meal.ID, owner).Scan(&beforeRevisions, &beforeChanges, &beforeCursor)
				if err != nil {
					t.Fatal(err)
				}
				expectStockError(t, request(handler, http.MethodPatch, path+"/portion", "too-large", `{"revision":4,"grams":501}`), http.StatusConflict, "insufficient_stock", "")
				expectStockBalance(t, handler, lot.ID, want)
				current := decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
				if current.ID != meal.ID || current.Grams != 150 || current.Revision != 4 {
					t.Fatalf("failed patch changed meal: %+v", current)
				}
				var revisions, changes, cursor int
				err = pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM meal_revisions WHERE meal_id=$1), (SELECT count(*) FROM meal_changes WHERE account_id=$2), (SELECT sync_cursor FROM accounts WHERE id=$2)`, meal.ID, owner).Scan(&revisions, &changes, &cursor)
				if err != nil || revisions != beforeRevisions || changes != beforeChanges || cursor != beforeCursor {
					t.Fatalf("failed patch wrote state: revisions=%d changes=%d cursor=%d err=%v", revisions, changes, cursor, err)
				}
			}
			deletePath := path + "?revision=4"
			expectStatus(t, request(handler, http.MethodDelete, deletePath, "delete", ""), http.StatusNoContent)
			expectStockBalance(t, handler, lot.ID, 500000)
			expectStatus(t, request(handler, http.MethodDelete, deletePath, "delete", ""), http.StatusNoContent)
			expectStockBalance(t, handler, lot.ID, 500000)
		})
	}
}

// Correcting or deleting an earlier meal cannot reopen a lot explicitly finished later.
func TestWeightPortionCorrectionDoesNotReopenFinishedLot(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "321", FD: "654", FP: "987"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []nutrition.ReceiptItem{{Name: "Вымышленная упаковка", QuantityMilli: 500000, QuantityUnit: "g"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "finished-create", stockMealBody(lot.ID, 180000, "g")), http.StatusCreated)
	if _, _, err := store.FinishStockLot(t.Context(), owner, "finished-lot", lot.ID); err != nil {
		t.Fatal(err)
	}
	path := "/v1/meals/" + meal.ID
	updated := decode[nutrition.Meal](t, request(handler, http.MethodPatch, path+"/portion", "finished-shrink", `{"revision":1,"grams":100}`), http.StatusOK)
	if updated.Grams != 100 || updated.Revision != 2 {
		t.Fatalf("unexpected correction: %+v", updated)
	}
	finished := decode[nutrition.StockLot](t, request(handler, http.MethodGet, lotsPath+"/"+lot.ID, "", ""), http.StatusOK)
	if finished.FinishedAt == nil || finished.RemainingQuantityMilli != 0 {
		t.Fatalf("correction reopened finished lot: %+v", finished)
	}
	expectStatus(t, request(handler, http.MethodDelete, path+"?revision=2", "finished-delete", ""), http.StatusNoContent)
	finished = decode[nutrition.StockLot](t, request(handler, http.MethodGet, lotsPath+"/"+lot.ID, "", ""), http.StatusOK)
	if finished.FinishedAt == nil || finished.RemainingQuantityMilli != 0 {
		t.Fatalf("delete reopened finished lot: %+v", finished)
	}
}

func TestLinkedWeightPortionOAuthInventoryPermission(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	rest := NewHandler(store, testSessions{account: owner})
	receipt, _, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "4321", FD: "7654", FP: "9876"}, PurchasedAt: time.Now().Add(-time.Hour),
		Items: []nutrition.ReceiptItem{{Name: "Тестовая крупа", QuantityMilli: 500000, QuantityUnit: "g"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lot := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	linked := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", "scope-create-linked", stockMealBody(lot.ID, 180000, "g")), http.StatusCreated)
	ordinary := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", "scope-create-ordinary", `{"name":"Тест","date":"2026-11-24","grams":180}`), http.StatusCreated)
	const resource, issuer = "https://mcp.example.test/mcp", "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: "scope-owner", ClientID: "scope-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`, issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	all := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, all); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{
		"meal-only": {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}},
		"both":      {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: all},
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	mealOnly, err := mealMCPClient(ctx, server.URL+"/mcp", "meal-only")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mealOnly.Close() })
	both, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = both.Close() })
	args := correctionArguments(linked.ID, 250, linked.Revision, "scope-linked")
	expectMCPToolError(t, callMCPTool(t, mealOnly, "correct_meal_portion", args), apiError{Code: "inventory_write_required"})
	current := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+linked.ID, "", ""), http.StatusOK)
	if current.Grams != 180 || current.Revision != linked.Revision {
		t.Fatalf("denied correction changed meal: %+v", current)
	}
	expectStockBalance(t, rest, lot.ID, 320000)
	result := callMCPTool(t, mealOnly, "correct_meal_portion", correctionArguments(ordinary.ID, 100, ordinary.Revision, "scope-ordinary"))
	if result.IsError {
		t.Fatalf("ordinary correction failed: %+v", result)
	}
	updatedOrdinary := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+ordinary.ID, "", ""), http.StatusOK)
	if updatedOrdinary.Grams != 100 || updatedOrdinary.Revision != ordinary.Revision+1 {
		t.Fatalf("ordinary correction: %+v", updatedOrdinary)
	}
	result = callMCPTool(t, both, "correct_meal_portion", args)
	if result.IsError {
		t.Fatalf("authorized correction failed: %+v", result)
	}
	updated := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+linked.ID, "", ""), http.StatusOK)
	if updated.Grams != 250 || updated.Revision != linked.Revision+1 {
		t.Fatalf("authorized correction: %+v", updated)
	}
	expectStockBalance(t, rest, lot.ID, 250000)
}
