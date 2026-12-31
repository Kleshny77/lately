package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestConcurrentLinkedWeightPortionCorrections(t *testing.T) {
	for _, sameKey := range []bool{false, true} {
		name := "different keys"
		if sameKey {
			name = "same key"
		}
		t.Run(name, func(t *testing.T) {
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
			meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "create", stockMealBody(lot.ID, 180000, "g")), http.StatusCreated)
			path := "/v1/meals/" + meal.ID
			expectStockBalance(t, handler, lot.ID, 320000)
			type result struct {
				response  *httptest.ResponseRecorder
				key, body string
				grams     int
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for i, grams := range []int{210, 260} {
				key := fmt.Sprintf("race-%d", i)
				if sameKey {
					key = "race-same"
					grams = 210
				}
				body := fmt.Sprintf(`{"revision":%d,"grams":%d}`, meal.Revision, grams)
				go func(key, body string, grams int) {
					<-start
					results <- result{request(handler, http.MethodPatch, path+"/portion", key, body), key, body, grams}
				}(key, body, grams)
			}
			close(start)
			a, b := <-results, <-results
			var winner, loser result
			if sameKey {
				if a.response.Code != http.StatusOK || b.response.Code != http.StatusOK || a.response.Body.String() != b.response.Body.String() {
					t.Fatalf("same-key responses: %d %s / %d %s", a.response.Code, a.response.Body, b.response.Code, b.response.Body)
				}
				winner = a
			} else {
				if a.response.Code == http.StatusOK && b.response.Code == http.StatusConflict {
					winner, loser = a, b
				} else if b.response.Code == http.StatusOK && a.response.Code == http.StatusConflict {
					winner, loser = b, a
				} else {
					t.Fatalf("expected one success and one conflict: %d %s / %d %s", a.response.Code, a.response.Body, b.response.Code, b.response.Body)
				}
				conflict := decode[apiError](t, loser.response, http.StatusConflict)
				if conflict.Code != "revision_conflict" || conflict.Current == nil || conflict.Current.ID != meal.ID || conflict.Current.Grams != winner.grams || conflict.Current.Revision != meal.Revision+1 {
					t.Fatalf("unexpected conflict: %+v", conflict)
				}
			}
			check := func(grams int, revision int64, revisionCount, changeCount int) {
				t.Helper()
				current := decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
				if current.ID != meal.ID || current.Grams != grams || current.Revision != revision {
					t.Fatalf("unexpected current meal: %+v", current)
				}
				expectStockBalance(t, handler, lot.ID, int64(500000-grams*1000))
				var revisions, changes int
				err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM meal_revisions WHERE meal_id=$1), (SELECT count(*) FROM meal_changes WHERE meal_id=$1)`, meal.ID).Scan(&revisions, &changes)
				if err != nil || revisions != revisionCount || changes != changeCount {
					t.Fatalf("history: revisions=%d changes=%d err=%v", revisions, changes, err)
				}
			}
			check(winner.grams, meal.Revision+1, 2, 2)
			var initialGrams, winningGrams int
			err = pool.QueryRow(t.Context(), `SELECT (SELECT (snapshot->>'grams')::int FROM meal_revisions WHERE meal_id=$1 AND revision=$2), (SELECT (snapshot->>'grams')::int FROM meal_revisions WHERE meal_id=$1 AND revision=$3)`, meal.ID, meal.Revision, meal.Revision+1).Scan(&initialGrams, &winningGrams)
			if err != nil || initialGrams != 180 || winningGrams != winner.grams {
				t.Fatalf("revision snapshots: initial=%d winner=%d err=%v", initialGrams, winningGrams, err)
			}
			laterBody := fmt.Sprintf(`{"revision":%d,"grams":120}`, meal.Revision+1)
			expectStatus(t, request(handler, http.MethodPatch, path+"/portion", "later", laterBody), http.StatusOK)
			check(120, meal.Revision+2, 3, 3)
			replay := request(handler, http.MethodPatch, path+"/portion", winner.key, winner.body)
			if replay.Code != http.StatusOK || replay.Body.String() != winner.response.Body.String() {
				t.Fatalf("winner replay: %d %s", replay.Code, replay.Body)
			}
			check(120, meal.Revision+2, 3, 3)
			expectStatus(t, request(handler, http.MethodDelete, fmt.Sprintf("%s?revision=%d", path, meal.Revision+2), "delete", ""), http.StatusNoContent)
			expectStockBalance(t, handler, lot.ID, 500000)
		})
	}
}
