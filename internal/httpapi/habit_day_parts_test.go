package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestHabitDayPartsReadsOrderedSnapshot(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	const (
		previous = "2024-02-28"
		start    = "2024-02-29"
		next     = "2024-03-01"
	)
	habit, err := store.CreateCompoundHabit(t.Context(), owner, "Уход", start, []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/habits/" + strings.ToUpper(habit.ID) + "/parts"
	check := func(day string, count int, goal string, morningDone, eveningDone bool) {
		t.Helper()
		w := requestWithToken(handler, bearer, http.MethodGet, path+"?date="+day, "", "")
		wantJSON := fmt.Sprintf(`{"date":%q,"completed_count":%d,"goal":%s,"parts":[
			{"id":%q,"name":"Утро","completed":%t},
			{"id":%q,"name":"Вечер","completed":%t}]}`,
			day, count, goal, habit.Parts[0].ID, morningDone, habit.Parts[1].ID, eveningDone)
		var want map[string]any
		if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
			t.Fatal(err)
		}
		got := decode[map[string]any](t, w, http.StatusOK)
		if w.Header().Get("Cache-Control") != "no-store" || !reflect.DeepEqual(got, want) {
			t.Fatalf("parts on %s = %#v, want %#v", day, got, want)
		}
	}
	mark := func(day string, index int) {
		t.Helper()
		target := habitPartCompletionPath(habit.ID, habit.Parts[index].ID, day)
		expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, target, "", ""))
	}
	check(previous, 0, "null", false, false)
	check(start, 0, "2", false, false)
	mark(start, 0)
	check(start, 1, "2", true, false)
	check(next, 0, "2", false, false)
	mark(next, 1)
	check(next, 1, "2", false, true)
	check(start, 1, "2", true, false)
	check(previous, 0, "null", false, false)
}

func TestHabitDayPartsAuthorizationAndQuery(t *testing.T) {
	store, handler, bearer, loginAs := setupHabitHistory(t)
	ctx := t.Context()
	compound, err := store.CreateCompoundHabit(ctx, owner, "Уход", "2024-02-29", []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	simple, err := store.CreateHabit(ctx, owner, "Чтение")
	if err != nil {
		t.Fatal(err)
	}
	path := func(id string) string { return "/v1/habits/" + id + "/parts" }
	const validQuery = "?date=2024-02-29"
	for _, accessToken := range []string{"", "wrong-token"} {
		expectUnauthorized(t, requestWithToken(handler, accessToken, http.MethodGet, path(compound.ID)+validQuery, "", ""))
	}
	w := requestWithToken(handler, bearer, http.MethodGet, path(simple.ID)+validQuery, "", "")
	expectHabitCompletionError(t, w, http.StatusConflict, apiError{Code: "habit_has_no_parts"})
	otherBearer := loginAs("other-account")
	for _, unavailable := range []struct{ accessToken, id string }{
		{otherBearer, simple.ID},
		{otherBearer, compound.ID},
		{bearer, "00000000-0000-0000-0000-000000000001"},
		{bearer, "invalid-habit-id"},
	} {
		w := requestWithToken(handler, unavailable.accessToken, http.MethodGet, path(unavailable.id)+validQuery, "", "")
		expectHabitCompletionError(t, w, http.StatusNotFound, apiError{Code: "habit_not_found"})
		if w.Body.String() != "{\"code\":\"habit_not_found\"}\n" {
			t.Fatalf("unexpected not-found response: %s", w.Body)
		}
	}
	for _, test := range []struct{ query, field string }{
		{"", "date"},
		{"?date=", "date"},
		{"?date=2024-02-30", "date"},
		{"?date=2024-2-29", "date"},
		{"?date=0000-02-29", "date"},
		{"?date=2024-02-29&d%61te=2024-02-29", "date"},
		{"?date=2024-02-%ZZ", "query"},
		{"?date=2024-02-29;unexpected=value", "query"},
	} {
		w := requestWithToken(handler, bearer, http.MethodGet, path(compound.ID)+test.query, "", "")
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodGet, path(compound.ID)+validQuery, "", ""))
}
