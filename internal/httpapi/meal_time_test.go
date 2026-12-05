package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestMealConsumedAtSeparatesRepeatedLocalHourAcrossFoodDays(t *testing.T) {
	const previous, day = "2024-11-02", "2024-11-03"
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	create := func(operation, timestamp string, protein int) *httptest.ResponseRecorder {
		return request(handler, http.MethodPost, "/v1/meals", operation, fmt.Sprintf(
			`{"name":"Тестовый приём","date":%q,"grams":100,"protein_mg_per_100g":%d,"consumed_at":%q}`,
			day, protein, timestamp,
		))
	}

	firstResponse := create("first-0130", "2024-11-03T01:30:00-04:00", 5000)
	first := decode[nutrition.Meal](t, firstResponse, http.StatusCreated)
	second := decode[nutrition.Meal](t, create("second-0130", "2024-11-03T01:30:00-05:00", 7000), http.StatusCreated)
	checkInstant := func(meal nutrition.Meal, hour int) {
		t.Helper()
		instant := time.Date(2024, 11, 3, hour, 30, 0, 0, time.UTC)
		if meal.ID == "" || meal.Date != day || meal.ConsumedAt == nil ||
			!meal.ConsumedAt.Equal(instant) || !meal.RecordedAt.After(instant) {
			t.Fatalf("meal did not retain the intended instant %s: %+v", instant, meal)
		}
	}
	checkInstant(first, 5)
	checkInstant(second, 6)
	if first.ID == second.ID {
		t.Fatal("two distinct local occurrences returned the same meal ID")
	}
	replayed := create("first-0130", "2024-11-03T05:30:00Z", 5000)
	expectStatus(t, replayed, http.StatusCreated)
	if replayed.Body.String() != firstResponse.Body.String() {
		t.Fatalf("equivalent timestamp changed the replay: %s", replayed.Body)
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snapshot.Cursor != 2 || len(snapshot.Meals) != 2 {
		t.Fatalf("retry changed the number of meals or sync changes: %+v", snapshot)
	}

	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	rule := nutrition.FoodDayBoundaryRule{Location: zone, Bedtime: &nutrition.FoodDayBedtime{Hour: 1, Minute: 45}}
	read := func(date string, protein int64) nutrition.FoodDayWindow {
		t.Helper()
		window, summary, err := store.FoodDaySummary(t.Context(), owner, date, rule, rule)
		if err != nil || summary.Date != date || summary.MealCount != 1 ||
			summary.KnownProtein == nil || *summary.KnownProtein != protein {
			t.Fatalf("food day %s: got %+v (%v), want one meal with %d mg", date, summary, err, protein)
		}
		return window
	}
	boundary := time.Date(2024, 11, 3, 5, 45, 0, 0, time.UTC)
	before, after := read(previous, 5000), read(day, 7000)
	if !before.End.Equal(boundary) || !after.Start.Equal(boundary) {
		t.Fatalf("food days did not meet at the first 01:45: end %s, start %s", before.End, after.Start)
	}
	calendar := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
	if calendar.MealCount != 2 || calendar.KnownProtein == nil || *calendar.KnownProtein != 12000 {
		t.Fatalf("calendar day did not retain both meals: %+v", calendar)
	}
}
