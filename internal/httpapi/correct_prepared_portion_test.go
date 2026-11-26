package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

func correctPreparedPortionBody(revision int64, basis string, numerator, denominator int64) string {
	return fmt.Sprintf(`{"revision":%d,"basis":%q,"fraction":{"numerator":%d,"denominator":%d}}`, revision, basis, numerator, denominator)
}

func TestCorrectPreparedPortionHTTPHistoryAndReplay(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	batch := preparedPortionFixture(t, store, handler, new(600))
	portionPath := preparedBatchesPath + "/" + batch.ID + "/portions"
	original := decode[nutrition.Meal](t, request(handler, http.MethodPost, portionPath, "eat-half", preparedPortionBody("whole", 1, 2)), http.StatusCreated)
	mealPath := "/v1/meals/" + original.ID
	correctionPath := mealPath + "/prepared-portion"
	quarterBody := correctPreparedPortionBody(original.Revision, "whole", 1, 4)
	quarterResponse := request(handler, http.MethodPatch, correctionPath, "correct-quarter", quarterBody)
	quarter := decode[nutrition.Meal](t, quarterResponse, http.StatusOK)
	if quarter.ID != original.ID || quarter.Name != original.Name || quarter.Date != original.Date || !quarter.RecordedAt.Equal(original.RecordedAt) ||
		quarter.Revision != 2 || quarter.Grams != 150 || quarter.ProteinMg == nil || *quarter.ProteinMg != 4375 ||
		quarter.PreparedPortion == nil || quarter.PreparedPortion.BatchID != batch.ID ||
		quarter.PreparedPortion.Fraction.Numerator != 1 || quarter.PreparedPortion.Fraction.Denominator != 4 ||
		quarterResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected correction: %+v, response %s", quarter, quarterResponse.Body)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 3, 4)

	stale := decode[apiError](t, request(handler, http.MethodPatch, correctionPath, "stale", quarterBody), http.StatusConflict)
	if stale.Code != "revision_conflict" || !reflect.DeepEqual(stale.Current, &quarter) {
		t.Fatalf("revision conflict got %+v, want current meal %+v", stale, quarter)
	}
	expectStockError(t, request(handler, http.MethodPatch, correctionPath, "correct-quarter", correctPreparedPortionBody(1, "whole", 1, 3)),
		http.StatusConflict, "operation_id_reused", "")
	readDay := func(wantProtein int64) {
		t.Helper()
		summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
		if summary.MealCount != 1 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != wantProtein {
			t.Fatalf("daily summary %+v, want one meal with protein %d mg", summary, wantProtein)
		}
	}
	readDay(4375)

	half := decode[nutrition.Meal](t, request(handler, http.MethodPatch, correctionPath, "correct-half", correctPreparedPortionBody(2, "whole", 1, 2)), http.StatusOK)
	wantHalf := original
	wantHalf.Revision = 3
	if !reflect.DeepEqual(half, wantHalf) {
		t.Fatalf("restoring original fraction got %+v, want %+v", half, wantHalf)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 1, 2)
	readDay(8750)
	uppercasePath := "/v1/meals/" + strings.ToUpper(original.ID) + "/prepared-portion"
	replayed := decode[nutrition.Meal](t, request(handler, http.MethodPatch, uppercasePath, "correct-quarter", correctPreparedPortionBody(1, "whole", 2, 8)), http.StatusOK)
	if !reflect.DeepEqual(replayed, quarter) {
		t.Fatalf("replay after newer changes got %+v, want %+v", replayed, quarter)
	}
	wantHistory := []nutrition.Meal{original, quarter, half}
	history := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(history, wantHistory) {
		t.Fatalf("unexpected revision history: %+v", history)
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)
	if snapshot.Cursor != 3 || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{half}) {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	changes := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, "/v1/sync/changes?after=1", "", ""), http.StatusOK)
	if changes.Cursor != 3 || changes.HasMore || len(changes.Changes) != 2 {
		t.Fatalf("unexpected change page: %+v", changes)
	}
	for i, meal := range wantHistory[1:] {
		change := changes.Changes[i]
		if change.Cursor != int64(i+2) || change.Kind != "upsert" || change.MealID != meal.ID || !reflect.DeepEqual(change.Meal, &meal) {
			t.Fatalf("unexpected change: %+v", change)
		}
	}
	expectStockBalance(t, handler, batch.Ingredients[0].LotID, 0)
}

func TestCorrectPreparedPortionHTTPRemainingAndErrors(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	batch := preparedPortionFixture(t, store, handler, nil)
	portionPath := preparedBatchesPath + "/" + batch.ID + "/portions"
	first := decode[nutrition.Meal](t, request(handler, http.MethodPost, portionPath, "eat-first", preparedPortionBody("whole", 1, 5)), http.StatusCreated)
	second := decode[nutrition.Meal](t, request(handler, http.MethodPost, portionPath, "eat-second", preparedPortionBody("remaining", 1, 2)), http.StatusCreated)
	mealPath := "/v1/meals/" + first.ID
	path := mealPath + "/prepared-portion"
	body := correctPreparedPortionBody(first.Revision, "remaining", 1, 2)
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPatch, path, "correct", body))
	expectStockError(t, request(other, http.MethodPatch, path, "correct", body), http.StatusNotFound, "meal_not_found", "")
	for _, id := range []string{"invalid-id", "ac287016-4f2b-4b15-8b44-80394af36c33"} {
		expectStockError(t, request(handler, http.MethodPatch, "/v1/meals/"+id+"/prepared-portion", "correct", body),
			http.StatusNotFound, "meal_not_found", "")
	}
	expectStockError(t, request(handler, http.MethodPatch, path, "", body), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{body + " {}", "body"},
		{strings.Replace(body, `"numerator":`, `"mystery":true,"numerator":`, 1), "body"},
		{correctPreparedPortionBody(0, "whole", 1, 2), "revision"},
		{correctPreparedPortionBody(9007199254740991, "whole", 1, 2), "revision"},
		{correctPreparedPortionBody(1, "weight", 1, 2), "basis"},
		{correctPreparedPortionBody(1, "whole", 3, 2), "fraction"},
	} {
		expectStockError(t, request(handler, http.MethodPatch, path, "correct", test.body), http.StatusBadRequest, "invalid_request", test.field)
	}
	ordinary := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "ordinary", create), http.StatusCreated)
	expectStockError(t, request(handler, http.MethodPatch, "/v1/meals/"+ordinary.ID+"/prepared-portion", "correct", body),
		http.StatusConflict, "meal_has_no_prepared_portion", "")
	expectStockError(t, request(handler, http.MethodPatch, path, "ordinary", body), http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(handler, http.MethodPatch, path, "correct", correctPreparedPortionBody(1, "whole", 7, 10)),
		http.StatusConflict, "insufficient_prepared_batch", "")
	expectStockError(t, request(handler, http.MethodPatch, path, "correct", correctPreparedPortionBody(1, "whole", 1, 9007199254740991)),
		http.StatusConflict, "prepared_fraction_limit", "")
	expectPreparedBatchFraction(t, handler, batch.ID, 2, 5)

	response := request(handler, http.MethodPatch, path, "correct", body)
	corrected := decode[nutrition.Meal](t, response, http.StatusOK)
	if corrected.PreparedPortion == nil || corrected.PreparedPortion.Fraction.Numerator != 3 || corrected.PreparedPortion.Fraction.Denominator != 10 ||
		corrected.ProteinMg == nil || *corrected.ProteinMg != 5250 || corrected.Revision != 2 {
		t.Fatalf("unexpected correction relative to available fraction: %+v", corrected)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if _, hasGrams := fields["grams"]; hasGrams {
		t.Fatalf("unknown grams appeared in response: %s", response.Body)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 3, 10)
	expectStatus(t, request(handler, http.MethodDelete, mealPath+"?revision=2", "delete-corrected", ""), http.StatusNoContent)
	expectPreparedBatchFraction(t, handler, batch.ID, 3, 5)
	if read := decode[nutrition.Meal](t, request(handler, http.MethodGet, "/v1/meals/"+second.ID, "", ""), http.StatusOK); !reflect.DeepEqual(read, second) {
		t.Fatalf("other portion changed: %+v, want %+v", read, second)
	}
	expectStockError(t, request(handler, http.MethodPatch, path, "correct-deleted", body), http.StatusNotFound, "meal_not_found", "")
}
