package httpapi

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/habits"
)

const habitHistoryTestCredential = "synthetic-habit-history-key"

func setupHabitHistory(t *testing.T) (*habits.Store, http.Handler, string, func(string) string) {
	t.Helper()
	store, pool := openStore(t, testDatabase(t))
	habitStore := habits.NewStore(pool)
	if err := habitStore.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	verifier, err := accounts.NewDevVerifier(habitHistoryTestCredential)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithHabits(store, accounts.NewService(pool, verifier, owner), habitStore)
	session := decode[accounts.IssuedSession](t, requestWithToken(handler, "", http.MethodPost, loginPath, "",
		`{"credential":"`+habitHistoryTestCredential+`"}`), http.StatusCreated)
	loginAs := func(account string) string {
		t.Helper()
		session, err := accounts.NewService(pool, verifier, account).Login(t.Context(), habitHistoryTestCredential)
		if err != nil {
			t.Fatal(err)
		}
		return session.AccessToken
	}
	return habitStore, handler, session.AccessToken, loginAs
}

func TestHabitHistoryScales(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	ctx := t.Context()
	habit, err := store.CreateHabit(ctx, owner, "Чтение")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(ctx, owner, habit.ID, "2024-02-27", new(1)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(ctx, owner, habit.ID, "2024-02-29", nil); err != nil {
		t.Fatal(err)
	}
	for _, mark := range []struct{ day, id string }{
		{"2024-02-27", "aaaaaaaa-1234-4abc-8def-1234567890ab"},
		{"2024-02-27", "bbbbbbbb-1234-4abc-8def-1234567890ab"},
		{"2024-02-29", "cccccccc-1234-4abc-8def-1234567890ab"},
	} {
		if created, err := store.RecordCompletion(ctx, owner, habit.ID, mark.day, mark.id); !created || err != nil {
			t.Fatalf("record completion: created=%v, err=%v", created, err)
		}
	}
	path := "/v1/habits/" + strings.ToUpper(habit.ID) + "/history"
	for _, test := range []struct{ query, want string }{
		{
			"from=2024-02-27&to=2024-02-28&group_by=day",
			`{"group_by":"day","periods":[
				{"period_start":"2024-02-27","first_day":"2024-02-27","last_day":"2024-02-27","completed_count":2,"goal_total":"1","days_with_goal":1,"days_meeting_goal":1},
				{"period_start":"2024-02-28","first_day":"2024-02-28","last_day":"2024-02-28","completed_count":0,"goal_total":"1","days_with_goal":1,"days_meeting_goal":0}]}`,
		},
		{
			"from=2024-02-27&to=2024-02-28&group_by=week",
			`{"group_by":"week","periods":[
				{"period_start":"2024-02-26","first_day":"2024-02-27","last_day":"2024-02-28","completed_count":2,"goal_total":"2","days_with_goal":2,"days_meeting_goal":1}]}`,
		},
		{
			"from=2024-02-27&to=2024-02-28&group_by=month",
			`{"group_by":"month","periods":[
				{"period_start":"2024-02-01","first_day":"2024-02-27","last_day":"2024-02-28","completed_count":2,"goal_total":"2","days_with_goal":2,"days_meeting_goal":1}]}`,
		},
		{
			"from=2024-02-29&to=2024-02-29&group_by=day",
			`{"group_by":"day","periods":[
				{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0}]}`,
		},
		{
			"from=2024-02-29&to=2024-02-29&group_by=month",
			`{"group_by":"month","periods":[
				{"period_start":"2024-02-01","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0}]}`,
		},
	} {
		t.Run(test.query, func(t *testing.T) {
			expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, path+"?"+test.query, "", ""), test.want)
		})
	}
}

func TestHabitHistoryCompoundAndLargeGoal(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	ctx := t.Context()
	compound, err := store.CreateCompoundHabit(ctx, owner, "Уход", "2024-02-29", []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	if created, err := store.RecordPartCompletion(ctx, owner, compound.ID, compound.Parts[0].ID, "2024-02-29"); !created || err != nil {
		t.Fatalf("record part: created=%v, err=%v", created, err)
	}
	path := "/v1/habits/" + compound.ID + "/history?from=2024-02-28&to=2024-03-01&group_by=month"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, path, "", ""),
		`{"group_by":"month","periods":[
			{"period_start":"2024-02-01","first_day":"2024-02-28","last_day":"2024-02-29","completed_count":1,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0},
			{"period_start":"2024-03-01","first_day":"2024-03-01","last_day":"2024-03-01","completed_count":0,"goal_total":"2","days_with_goal":1,"days_meeting_goal":0}]}`)

	large, err := store.CreateHabit(ctx, owner, "Прогулка")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(ctx, owner, large.ID, "2024-02-27", new(math.MaxInt)); err != nil {
		t.Fatal(err)
	}
	total := new(big.Int).Mul(big.NewInt(math.MaxInt), big.NewInt(3)).String()
	path = "/v1/habits/" + large.ID + "/history?from=2024-02-27&to=2024-02-29&group_by=week"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, path, "", ""), fmt.Sprintf(
		`{"group_by":"week","periods":[
			{"period_start":"2024-02-26","first_day":"2024-02-27","last_day":"2024-02-29","completed_count":0,"goal_total":%q,"days_with_goal":3,"days_meeting_goal":0}]}`, total))
}

func TestHabitHistoryAuthorizationAndQuery(t *testing.T) {
	store, handler, bearer, loginAs := setupHabitHistory(t)
	habit, err := store.CreateHabit(t.Context(), owner, "Ходьба")
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/habits/" + habit.ID + "/history"
	valid := "?from=2024-02-28&to=2024-03-01&group_by=week"
	for _, key := range []string{"", "wrong-token"} {
		expectUnauthorized(t, requestWithToken(handler, key, http.MethodGet, path+valid, "", ""))
	}
	for _, unavailable := range []struct{ bearer, id string }{
		{loginAs("other-account"), habit.ID},
		{bearer, "00000000-0000-0000-0000-000000000001"},
		{bearer, "bad-id"},
	} {
		w := requestWithToken(handler, unavailable.bearer, http.MethodGet, "/v1/habits/"+unavailable.id+"/history"+valid, "", "")
		expectStatus(t, w, http.StatusNotFound)
		if w.Body.String() != "{\"code\":\"habit_not_found\"}\n" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected private error: %s", w.Body.String())
		}
	}
	for _, test := range []struct{ query, field string }{
		{"to=2024-03-01&group_by=week", "range"},
		{"from=2024-02-28&group_by=week", "range"},
		{"from=&to=2024-03-01&group_by=week", "range"},
		{"from=2024-02-30&to=2024-03-01&group_by=week", "range"},
		{"from=2024-03-02&to=2024-03-01&group_by=week", "range"},
		{"from=2024-01-01&to=2025-01-01&group_by=week", "range"},
		{"from=2024-02-28&fr%6Fm=2024-02-28&to=2024-03-01&group_by=week", "range"},
		{"from=2024-02-28&to=2024-03-01&to=2024-03-01&group_by=week", "range"},
		{"from=2024-02-28&to=2024-03-01", "group_by"},
		{"from=2024-02-28&to=2024-03-01&group_by=year", "group_by"},
		{"from=2024-02-28&to=2024-03-01&group_by=week&group_by=week", "group_by"},
		{"from=2024-02-%ZZ&to=2024-03-01&group_by=week", "query"},
		{"from=2024-02-28;to=2024-03-01&group_by=week", "query"},
	} {
		w := requestWithToken(handler, bearer, http.MethodGet, path+"?"+test.query, "", "")
		got := decode[apiError](t, w, http.StatusBadRequest)
		if got != (apiError{Code: "invalid_request", Field: test.field}) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("query %s returned %+v, want invalid field %s", test.query, got, test.field)
		}
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodGet, path+valid, "", ""))
}

func expectHabitHistory(t *testing.T, response *httptest.ResponseRecorder, expectedJSON string) {
	t.Helper()
	var want map[string]any
	if err := json.Unmarshal([]byte(expectedJSON), &want); err != nil {
		t.Fatal(err)
	}
	got := decode[map[string]any](t, response, http.StatusOK)
	if response.Header().Get("Cache-Control") != "no-store" || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected habit history: %#v, want %#v", got, want)
	}
}
