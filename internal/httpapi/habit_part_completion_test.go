package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func habitPartCompletionPath(habitID, partID, date string) string {
	return "/v1/habits/" + habitID + "/parts/" + partID + "/completions/" + date
}

func TestHabitPartCompletionReplayCalendarAndNewDay(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	const startDay = "2024-02-29"
	const nextDay = "2024-03-01"
	habit, err := store.CreateCompoundHabit(t.Context(), owner, "Уход", startDay, []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	morning, evening := habit.Parts[0].ID, habit.Parts[1].ID
	put := func(habitID, partID, day string) *httptest.ResponseRecorder {
		return requestWithToken(handler, bearer, http.MethodPut, habitPartCompletionPath(habitID, partID, day), "", "")
	}
	historyPath := "/v1/habits/" + habit.ID + "/history"
	assertStartDay := func(count int) {
		t.Helper()
		path := historyPath + "?from=2024-02-29&to=2024-02-29&group_by=day"
		expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, path, "", ""), fmt.Sprintf(
			`{"group_by":"day","periods":[
				{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":%d,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`, count))
	}
	expectHabitCompletionError(t, put(habit.ID, morning, "2024-02-28"), http.StatusConflict, apiError{Code: "habit_not_started"})
	assertStartDay(0)
	expectHabitCompletionAccepted(t, put(habit.ID, morning, startDay))
	expectHabitCompletionAccepted(t, put(strings.ToUpper(habit.ID), strings.ToUpper(morning), startDay))
	assertStartDay(1)

	const attempts = 8
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() {
			<-start
			responses <- put(habit.ID, evening, startDay)
		}()
	}
	close(start)
	for range attempts {
		expectHabitCompletionAccepted(t, <-responses)
	}

	expectHabitCompletionAccepted(t, put(habit.ID, morning, nextDay))
	expectHabitCompletionAccepted(t, put(habit.ID, morning, nextDay))
	path := historyPath + "?from=2024-02-28&to=2024-03-01&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, path, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-28","first_day":"2024-02-28","last_day":"2024-02-28","completed_count":0,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0},
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":2,"goal_total":"2","days_with_goal":1,"days_meeting_goal":1},
			{"period_start":"2024-03-01","first_day":"2024-03-01","last_day":"2024-03-01","completed_count":1,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)
}

func TestHabitPartCompletionValidatesRequestAndHidesInaccessibleParts(t *testing.T) {
	store, handler, bearer, loginAs := setupHabitHistory(t)
	ctx := t.Context()
	const startDay = "2024-02-29"
	habit, err := store.CreateCompoundHabit(ctx, owner, "Уход", startDay, []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	another, err := store.CreateCompoundHabit(ctx, owner, "Порядок", startDay, []string{"Убрать", "Вымыть"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.CreateCompoundHabit(ctx, "other-account", "Уход", startDay, []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	simple, err := store.CreateHabit(ctx, owner, "Чтение")
	if err != nil {
		t.Fatal(err)
	}
	partID := habit.Parts[0].ID
	path := habitPartCompletionPath(habit.ID, partID, startDay)
	for _, accessToken := range []string{"", "wrong-token"} {
		expectUnauthorized(t, requestWithToken(handler, accessToken, http.MethodPut, path, "", ""))
	}
	for _, test := range []struct{ accessToken, habitID, partID string }{
		{loginAs("other-account"), habit.ID, partID},
		{bearer, foreign.ID, foreign.Parts[0].ID},
		{bearer, habit.ID, foreign.Parts[0].ID},
		{bearer, habit.ID, another.Parts[0].ID},
		{bearer, simple.ID, partID},
		{bearer, habit.ID, "00000000-0000-0000-0000-000000000001"},
		{bearer, "00000000-0000-0000-0000-000000000001", partID},
		{bearer, habit.ID, "invalid-part"},
		{bearer, "invalid-habit", partID},
	} {
		// A date before the start must not reveal the existence of an inaccessible pair.
		target := habitPartCompletionPath(test.habitID, test.partID, "2024-02-28")
		w := requestWithToken(handler, test.accessToken, http.MethodPut, target, "", "")
		expectHabitCompletionError(t, w, http.StatusNotFound, apiError{Code: "habit_part_not_found"})
		if w.Body.String() != "{\"code\":\"habit_part_not_found\"}\n" {
			t.Fatalf("unexpected not-found response: %s", w.Body)
		}
	}
	for _, invalidDay := range []string{"2024-02-30", "2024-2-29", "0000-02-29"} {
		w := requestWithToken(handler, bearer, http.MethodPut, habitPartCompletionPath(habit.ID, partID, invalidDay), "", "")
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: "date"})
	}
	for _, body := range []string{" ", `{}`, `null`} {
		w := requestWithToken(handler, bearer, http.MethodPut, path, "", body)
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: "body"})
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodPut, path, "", ""))
	for _, target := range []struct{ account, habitID string }{{owner, habit.ID}, {owner, another.ID}, {"other-account", foreign.ID}} {
		progress, err := store.CompoundProgress(ctx, target.account, target.habitID, startDay)
		if err != nil || progress.CompletedCount != 0 {
			t.Fatalf("rejected requests changed the count: %+v, err=%v", progress, err)
		}
	}
}
