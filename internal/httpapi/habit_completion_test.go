package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	completionTestID    = "a2345678-1234-4abc-8def-1234567890ab"
	anotherCompletionID = "b2345678-1234-4abc-8def-1234567890ab"
	habitCompletionBody = `{"date":"2024-02-29"}`
	otherDayCompletion  = `{"date":"2024-03-01"}`
)

func TestHabitCompletionReplayAndCalendar(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	habit, err := store.CreateHabit(t.Context(), owner, "Чтение")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(t.Context(), owner, habit.ID, "2024-02-29", new(2)); err != nil {
		t.Fatal(err)
	}
	path := "/v1/habits/" + habit.ID
	first := path + "/completions/" + completionTestID
	expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, first, "", habitCompletionBody))
	replay := "/v1/habits/" + strings.ToUpper(habit.ID) + "/completions/" + strings.ToUpper(completionTestID)
	expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, replay, "", habitCompletionBody))
	expectedDay := path + "/history?from=2024-02-29&to=2024-02-29&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, expectedDay, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)
	conflict := requestWithToken(handler, bearer, http.MethodPut, first, "", otherDayCompletion)
	expectHabitCompletionError(t, conflict, http.StatusConflict, apiError{Code: "completion_id_reused"})

	const attempts = 8
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() {
			<-start
			responses <- requestWithToken(handler, bearer, http.MethodPut, path+"/completions/"+anotherCompletionID, "", habitCompletionBody)
		}()
	}
	close(start)
	for range attempts {
		expectHabitCompletionAccepted(t, <-responses)
	}

	history := path + "/history?from=2024-02-29&to=2024-03-01&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":2,"goal_total":"2","days_with_goal":1,"days_meeting_goal":1},
			{"period_start":"2024-03-01","first_day":"2024-03-01","last_day":"2024-03-01","completed_count":0,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)
}

func TestHabitCompletionRejectsInvalidRequestsAndProtectsOwnership(t *testing.T) {
	store, handler, bearer, loginAs := setupHabitHistory(t)
	habit, err := store.CreateHabit(t.Context(), owner, "Ходьба")
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/habits/" + habit.ID + "/completions/"
	for _, accessToken := range []string{"", "wrong-token"} {
		w := requestWithToken(handler, accessToken, http.MethodPut, path+completionTestID, "", habitCompletionBody)
		expectUnauthorized(t, w)
	}
	for _, test := range []struct{ accountToken, habitID string }{
		{loginAs("other-account"), habit.ID},
		{bearer, "00000000-0000-0000-0000-000000000001"},
		{bearer, "invalid-habit-id"},
	} {
		w := requestWithToken(handler, test.accountToken, http.MethodPut, "/v1/habits/"+test.habitID+"/completions/"+completionTestID,
			"", habitCompletionBody)
		expectHabitCompletionError(t, w, http.StatusNotFound, apiError{Code: "habit_not_found"})
	}
	w := requestWithToken(handler, bearer, http.MethodPut, path+"invalid-completion-id", "", habitCompletionBody)
	expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: "completion_id"})
	for _, test := range []struct{ body, field string }{
		{`{"date":"2024-02-30"}`, "date"},
		{`{"date":"2024-2-29"}`, "date"},
		{`{}`, "date"},
		{`{"date":null}`, "date"},
		{`{"date":123}`, "body"},
		{`{"date":"2024-02-29","account_id":"other-account"}`, "body"},
		{habitCompletionBody + " {}", "body"},
		{habitCompletionBody + strings.Repeat(" ", habitCompletionBodyLimitBytes), "body"},
		{`null`, "body"},
		{`[]`, "body"},
		{`{"date":"2024-02-29"`, "body"},
		{"", "body"},
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path+completionTestID, "", test.body)
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodPut, path+completionTestID, "", habitCompletionBody))
	if progress, err := store.DailyProgress(t.Context(), owner, habit.ID, "2024-02-29"); err != nil || progress.CompletedCount != 0 {
		t.Fatalf("rejected requests changed the count: %+v, err=%v", progress, err)
	}
}

func TestHabitCompletionRejectsCompoundHabitWithoutChangingParts(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	habit, err := store.CreateCompoundHabit(t.Context(), owner, "Уход", "2024-02-29", []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	if created, err := store.RecordPartCompletion(t.Context(), owner, habit.ID, habit.Parts[1].ID, "2024-02-29"); err != nil || !created {
		t.Fatalf("record part: created=%t, err=%v", created, err)
	}
	path := "/v1/habits/" + habit.ID + "/completions/" + completionTestID
	w := requestWithToken(handler, bearer, http.MethodPut, path, "", habitCompletionBody)
	expectHabitCompletionError(t, w, http.StatusConflict, apiError{Code: "habit_uses_parts"})
	progress, err := store.CompoundProgress(t.Context(), owner, habit.ID, "2024-02-29")
	if err != nil || progress.CompletedCount != 1 || progress.Goal == nil || *progress.Goal != 2 ||
		len(progress.Parts) != 2 || progress.Parts[0].Completed || !progress.Parts[1].Completed {
		t.Fatalf("compound habit changed: %+v, err=%v", progress, err)
	}
}

func expectHabitCompletionAccepted(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	expectStatus(t, response, http.StatusNoContent)
	if response.Body.Len() != 0 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected completion response: %s, %v", response.Body, response.Header())
	}
}

func expectHabitCompletionError(t *testing.T, response *httptest.ResponseRecorder, status int, want apiError) {
	t.Helper()
	got := decode[apiError](t, response, status)
	if got != want || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("completion error: %+v, want %+v", got, want)
	}
}
