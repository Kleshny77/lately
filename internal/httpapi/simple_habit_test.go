package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const (
	simpleHabitTestID   = "a2345678-1234-4abc-8def-1234567890ab"
	simpleHabitTestBody = `{"name":"Крем для рук"}`
)

func TestSimpleHabitCreateReplayPreservesProgress(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	path := "/v1/habits/" + simpleHabitTestID
	uppercase := "/v1/habits/" + strings.ToUpper(simpleHabitTestID)
	created := requestWithToken(handler, bearer, http.MethodPut, uppercase, "", `{"name":" Крем для рук\t"}`)
	expectSimpleHabit(t, created, http.StatusCreated, simpleHabitTestID, "Крем для рук")
	mark := path + "/completions/" + completionTestID
	expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, mark, "", habitCompletionBody))
	expectHabitCompletionAccepted(t, requestWithToken(handler, bearer, http.MethodPut, mark, "", habitCompletionBody))
	replay := requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody)
	expectSimpleHabit(t, replay, http.StatusOK, simpleHabitTestID, "Крем для рук")
	history := path + "/history?from=2024-02-29&to=2024-02-29&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0}]}`)

	if err := store.SetGoal(t.Context(), owner, simpleHabitTestID, "2024-02-29", new(2)); err != nil {
		t.Fatal(err)
	}
	conflict := requestWithToken(handler, bearer, http.MethodPut, path, "", `{"name":"Другое имя"}`)
	expectHabitCompletionError(t, conflict, http.StatusConflict, apiError{Code: "habit_id_reused"})
	compound := requestWithToken(handler, bearer, http.MethodPut, path+"/compound", "", compoundHabitTestBody)
	expectHabitCompletionError(t, compound, http.StatusConflict, apiError{Code: "habit_id_reused"})
	expectSimpleHabit(t, requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody),
		http.StatusOK, simpleHabitTestID, "Крем для рук")
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)
}

func TestSimpleHabitCreateScopesAndKinds(t *testing.T) {
	_, handler, bearer, loginAs := setupHabitHistory(t)
	other := loginAs("other-account")
	path := "/v1/habits/" + simpleHabitTestID
	expectSimpleHabit(t, requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody),
		http.StatusCreated, simpleHabitTestID, "Крем для рук")
	expectSimpleHabit(t, requestWithToken(handler, other, http.MethodPut, path, "", `{"name":"Чтение"}`),
		http.StatusCreated, simpleHabitTestID, "Чтение")
	expectSimpleHabit(t, requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody),
		http.StatusOK, simpleHabitTestID, "Крем для рук")

	const independentID = "b2345678-1234-4abc-8def-1234567890ab"
	expectSimpleHabit(t, requestWithToken(handler, bearer, http.MethodPut, "/v1/habits/"+independentID, "", simpleHabitTestBody),
		http.StatusCreated, independentID, "Крем для рук")

	const compoundID = "c2345678-1234-4abc-8def-1234567890ab"
	compoundPath := "/v1/habits/" + compoundID
	original := decode[compoundHabitResponse](t,
		requestWithToken(handler, bearer, http.MethodPut, compoundPath+"/compound", "", compoundHabitTestBody), http.StatusCreated)
	conflict := requestWithToken(handler, bearer, http.MethodPut, compoundPath, "", `{"name":"Зубы"}`)
	expectHabitCompletionError(t, conflict, http.StatusConflict, apiError{Code: "habit_id_reused"})
	replay := decode[compoundHabitResponse](t,
		requestWithToken(handler, bearer, http.MethodPut, compoundPath+"/compound", "", compoundHabitTestBody), http.StatusOK)
	if !reflect.DeepEqual(replay, original) {
		t.Fatalf("compound parts changed: %+v, want %+v", replay, original)
	}
}

func TestSimpleHabitCreateConcurrentReplay(t *testing.T) {
	_, handler, bearer, _ := setupHabitHistory(t)
	const attempts = 6
	path := "/v1/habits/" + simpleHabitTestID
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() {
			<-start
			responses <- requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody)
		}()
	}
	close(start)
	var created int
	for range attempts {
		w := <-responses
		switch w.Code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
		}
		expectSimpleHabit(t, w, w.Code, simpleHabitTestID, "Крем для рук")
	}
	if created != 1 {
		t.Fatalf("created %d times, want one creation", created)
	}
}

func TestSimpleHabitCreateValidatesInputAndSession(t *testing.T) {
	_, handler, bearer, _ := setupHabitHistory(t)
	path := "/v1/habits/" + simpleHabitTestID
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPut, path, "", simpleHabitTestBody))
	w := requestWithToken(handler, bearer, http.MethodPut, "/v1/habits/bad-id", "", simpleHabitTestBody)
	expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: "id"})
	for _, test := range []struct{ body, field string }{
		{`{}`, "name"},
		{`{"name":null}`, "name"},
		{`{"name":" \t"}`, "name"},
		{`{"name":"\u0000"}`, "name"},
		{`{"name":"` + strings.Repeat("э", 161) + `"}`, "name"},
		{`{"name":4}`, "body"},
		{`{"name":"Крем для рук","goal":2}`, "body"},
		{simpleHabitTestBody + " {}", "body"},
		{simpleHabitTestBody + strings.Repeat(" ", simpleHabitBodyLimitBytes), "body"},
		{`null`, "body"},
		{"", "body"},
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path, "", test.body)
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	expectSimpleHabit(t, requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody),
		http.StatusCreated, simpleHabitTestID, "Крем для рук")
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodPut, path, "", simpleHabitTestBody))
}

func expectSimpleHabit(t *testing.T, response *httptest.ResponseRecorder, status int, id, name string) {
	t.Helper()
	got := decode[map[string]string](t, response, status)
	want := map[string]string{"id": id, "name": name}
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("simple habit response = %+v, want %+v", got, want)
	}
}
