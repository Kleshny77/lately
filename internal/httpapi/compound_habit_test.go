package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/habits"
)

const (
	compoundHabitTestID   = "a2345678-1234-4abc-8def-1234567890ab"
	compoundHabitTestDay  = "2024-02-29"
	compoundHabitTestBody = `{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","Вечер"]}`
)

func compoundHabitCreatePath(id string) string {
	return "/v1/habits/" + id + "/compound"
}

func TestCompoundHabitCreateReplayPreservesPartIDsAndProgress(t *testing.T) {
	_, handler, bearer, loginAs := setupHabitHistory(t)
	path := compoundHabitCreatePath(strings.ToUpper(compoundHabitTestID))
	created := requestWithToken(handler, bearer, http.MethodPut, path, "",
		`{"name":" Зубы\t","start_date":"2024-02-29","parts":[" Утро","Вечер\n"]}`)
	habit := expectCompoundHabitReceipt(t, created, http.StatusCreated, "Зубы", "Утро", "Вечер")
	for _, part := range habit.Parts {
		target := habitPartCompletionPath(habit.ID, part.ID, habit.StartDate)
		expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, target, "", ""))
	}
	for _, body := range []string{
		`{"name":"Другие зубы","start_date":"2024-02-29","parts":["Утро","Вечер"]}`,
		`{"name":"Зубы","start_date":"2024-02-28","parts":["Утро","Вечер"]}`,
		`{"name":"Зубы","start_date":"2024-02-29","parts":["Вечер","Утро"]}`,
		`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","День"]}`,
		`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","День","Вечер"]}`,
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path, "", body)
		expectHabitCompletionError(t, w, http.StatusConflict, apiError{Code: "habit_id_reused"})
	}
	replay := requestWithToken(handler, bearer, http.MethodPut, compoundHabitCreatePath(habit.ID), "", compoundHabitTestBody)
	if got := expectCompoundHabitReceipt(t, replay, http.StatusOK, "Зубы", "Утро", "Вечер"); !reflect.DeepEqual(got, habit) {
		t.Fatalf("replay returned %+v, want %+v", got, habit)
	}

	otherBearer := loginAs("other-account")
	otherBody := `{"name":"Уход","start_date":"2024-02-29","parts":["День","Ночь"]}`
	w := requestWithToken(handler, otherBearer, http.MethodPut, path, "", otherBody)
	other := expectCompoundHabitReceipt(t, w, http.StatusCreated, "Уход", "День", "Ночь")
	otherReplay := requestWithToken(handler, otherBearer, http.MethodPut, path, "", otherBody)
	if got := expectCompoundHabitReceipt(t, otherReplay, http.StatusOK, "Уход", "День", "Ночь"); !reflect.DeepEqual(got, other) {
		t.Fatalf("another account's replay returned %+v, want %+v", got, other)
	}
	foreignTarget := habitPartCompletionPath(habit.ID, other.Parts[0].ID, habit.StartDate)
	forbidden := requestWithToken(handler, bearer, http.MethodPut, foreignTarget, "", "")
	expectHabitCompletionError(t, forbidden, http.StatusNotFound, apiError{Code: "habit_part_not_found"})

	historyPath := "/v1/habits/" + habit.ID + "/history?from=2024-02-29&to=2024-02-29&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, historyPath, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":2,"goal_total":"2","days_with_goal":1,"days_meeting_goal":1}]}`)
	expectHabitHistory(t, requestWithToken(handler, otherBearer, http.MethodGet, historyPath, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":0,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)
}

func TestCompoundHabitCreateConcurrentReplay(t *testing.T) {
	_, handler, bearer, _ := setupHabitHistory(t)
	const attempts = 8
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() {
			<-start
			responses <- requestWithToken(handler, bearer, http.MethodPut, compoundHabitCreatePath(compoundHabitTestID), "", compoundHabitTestBody)
		}()
	}
	close(start)
	var created int
	var original *compoundHabitResponse
	for range attempts {
		w := <-responses
		switch w.Code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("unexpected concurrent response: %d %s", w.Code, w.Body)
		}
		got := expectCompoundHabitReceipt(t, w, w.Code, "Зубы", "Утро", "Вечер")
		if original == nil {
			original = &got
		} else if !reflect.DeepEqual(got, *original) {
			t.Fatalf("concurrent replay returned %+v, want %+v", got, *original)
		}
	}
	if created != 1 {
		t.Fatalf("created %d times, want one creation", created)
	}
}

func TestCompoundHabitCreateValidationAuthorizationAndSimpleHabit(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	ctx := t.Context()
	path := compoundHabitCreatePath(compoundHabitTestID)
	for _, key := range []string{"", "wrong-token"} {
		expectUnauthorized(t, requestWithToken(handler, key, http.MethodPut, path, "", compoundHabitTestBody))
	}
	w := requestWithToken(handler, bearer, http.MethodPut, compoundHabitCreatePath("invalid-id"), "", compoundHabitTestBody)
	expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: "id"})
	for _, test := range []struct{ body, field string }{
		{`{"name":" \t","start_date":"2024-02-29","parts":["Утро","Вечер"]}`, "name"},
		{`{"name":"Зубы","start_date":"2024-02-30","parts":["Утро","Вечер"]}`, "start_date"},
		{`{"name":"Зубы","start_date":"2024-2-29","parts":["Утро","Вечер"]}`, "start_date"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро"]}`, "parts"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","Утро "]}`, "parts"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","  "]}`, "parts"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":null}`, "parts"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро",1]}`, "body"},
		{`{"name":"Зубы","start_date":"2024-02-29","parts":["Утро","Вечер"],"account_id":"other-account"}`, "body"},
		{compoundHabitTestBody + " {}", "body"},
		{compoundHabitTestBody + strings.Repeat(" ", compoundHabitBodyLimitBytes), "body"},
		{`null`, "body"},
		{"", "body"},
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path, "", test.body)
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	if progress, err := store.CompoundProgress(ctx, owner, compoundHabitTestID, compoundHabitTestDay); !errors.Is(err, habits.ErrNotFound) {
		t.Fatalf("rejected requests created a habit: %+v, err=%v", progress, err)
	}
	simple, err := store.CreateHabit(ctx, owner, "Зубы")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(ctx, owner, simple.ID, compoundHabitTestDay, new(3)); err != nil {
		t.Fatal(err)
	}
	w = requestWithToken(handler, bearer, http.MethodPut, compoundHabitCreatePath(simple.ID), "", compoundHabitTestBody)
	expectHabitCompletionError(t, w, http.StatusConflict, apiError{Code: "habit_id_reused"})
	progress, err := store.DailyProgress(ctx, owner, simple.ID, compoundHabitTestDay)
	if err != nil || progress.Goal == nil || *progress.Goal != 3 || progress.CompletedCount != 0 {
		t.Fatalf("simple habit changed: %+v, err=%v", progress, err)
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodPut, path, "", compoundHabitTestBody))
}

func expectCompoundHabitReceipt(t *testing.T, response *httptest.ResponseRecorder, status int, name, firstPart, secondPart string) compoundHabitResponse {
	t.Helper()
	got := decode[compoundHabitResponse](t, response, status)
	if response.Header().Get("Cache-Control") != "no-store" || got.ID != compoundHabitTestID || got.Name != name ||
		got.StartDate != compoundHabitTestDay || len(got.Parts) != 2 ||
		got.Parts[0].Name != firstPart || got.Parts[1].Name != secondPart || got.Parts[0].ID == got.Parts[1].ID {
		t.Fatalf("unexpected compound habit receipt: %+v, headers %v", got, response.Header())
	}
	for _, part := range got.Parts {
		if id, valid := normalizeUUID(part.ID); !valid || id != part.ID {
			t.Fatalf("part ID must be a canonical UUID: %q", part.ID)
		}
	}
	return got
}
