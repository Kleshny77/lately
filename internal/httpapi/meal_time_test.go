package httpapi

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestMealConsumedAtSurvivesCorrectionAndSync(t *testing.T) {
	config := testDatabase(t)
	store, pool := openStore(t, config)
	handler := NewHandler(store, testSessions{account: owner})
	const body = `{"name":"Тестовый приём","date":"2024-04-04","grams":100,"protein_mg_per_100g":2000,"consumed_at":"2024-04-04T01:00:00.123456789+03:00"}`
	instant := time.Date(2024, 4, 3, 22, 0, 0, 123456000, time.UTC)

	original := request(handler, http.MethodPost, "/v1/meals", "timed-meal", body)
	meal := decode[nutrition.Meal](t, original, http.StatusCreated)
	check := func(candidate nutrition.Meal, revision int64) {
		t.Helper()
		if candidate.ID == "" || candidate.ID != meal.ID || candidate.Date != "2024-04-04" ||
			candidate.ConsumedAt == nil || !candidate.ConsumedAt.Equal(instant) ||
			!candidate.RecordedAt.Equal(meal.RecordedAt) || !candidate.RecordedAt.After(instant) ||
			candidate.Revision != revision {
			t.Fatalf("meal facts do not match revision %d: %+v", revision, candidate)
		}
	}
	check(meal, 1)

	path := "/v1/meals/" + meal.ID
	fixed := request(handler, http.MethodPatch, path+"/portion", "adjust-timed-meal", `{"revision":1,"grams":50}`)
	check(decode[nutrition.Meal](t, fixed, http.StatusOK), 2)

	pool.Close()
	store, _ = openStore(t, config)
	handler = NewHandler(store, testSessions{account: owner})
	replayBody := strings.Replace(body, "2024-04-04T01:00:00.123456789+03:00", "2024-04-03T22:00:00.123456789Z", 1)
	replay := request(handler, http.MethodPost, "/v1/meals", "timed-meal", replayBody)
	expectStatus(t, replay, http.StatusCreated)
	if replay.Body.String() != original.Body.String() {
		t.Fatalf("equivalent timestamp changed the replay: %s", replay.Body)
	}
	conflictBody := strings.Replace(body, "01:00:00", "01:01:00", 1)
	conflict := decode[apiError](t, request(handler, http.MethodPost, "/v1/meals", "timed-meal", conflictBody), http.StatusConflict)
	if conflict.Code != "operation_id_reused" {
		t.Fatalf("changed timestamp should conflict: %+v", conflict)
	}

	check(decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK), 2)
	history := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, path+"/revisions", "", ""), http.StatusOK)
	if len(history) != 2 {
		t.Fatalf("expected two revisions: %+v", history)
	}
	check(history[0], 1)
	check(history[1], 2)
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snapshot.Cursor != 2 || len(snapshot.Meals) != 1 {
		t.Fatalf("sync snapshot: %+v", snapshot)
	}
	check(snapshot.Meals[0], 2)
	page := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, changesPath+"?after=0", "", ""), http.StatusOK)
	if page.Cursor != 2 || page.HasMore || len(page.Changes) != 2 {
		t.Fatalf("sync changes: %+v", page)
	}
	for i, change := range page.Changes {
		if change.Meal == nil {
			t.Fatalf("expected an upsert snapshot: %+v", change)
		}
		check(*change.Meal, int64(i+1))
	}

	calendar := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/2024-04-04", "", ""), http.StatusOK)
	if calendar.MealCount != 1 || calendar.KnownProtein == nil || *calendar.KnownProtein != 1000 {
		t.Fatalf("wrong calendar date or total: %+v", calendar)
	}
	previous := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/2024-04-03", "", ""), http.StatusOK)
	if previous.MealCount != 0 {
		t.Fatalf("physical time moved the calendar date: %+v", previous)
	}
}

func TestMealConsumedAtRequiresAnExactTimestamp(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	for _, invalid := range []string{
		`"2024-04-04"`, `"2024-04-04T01:00:00"`, `"0001-01-01T00:00:00Z"`,
		`"2024-04-04T01:00:00+24:00"`, `"2024-04-04T01:00:00+00:60"`, `"2024-04-04T01:00:00,1Z"`,
	} {
		t.Run(invalid, func(t *testing.T) {
			body := `{"name":"Тест","date":"2024-04-04","grams":100,"consumed_at":` + invalid + `}`
			expectStatus(t, request(handler, http.MethodPost, "/v1/meals", "invalid-time", body), http.StatusBadRequest)
		})
	}
}
