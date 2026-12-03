package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestHabitGoalChangesHistoryAndSummaryFromSelectedDate(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	ctx := t.Context()
	habit, err := store.CreateHabit(ctx, owner, "Чтение")
	if err != nil {
		t.Fatal(err)
	}
	for _, mark := range []struct{ date, id string }{
		{"2024-02-27", "aaaaaaaa-1234-4abc-8def-1234567890ab"},
		{"2024-02-27", "bbbbbbbb-1234-4abc-8def-1234567890ab"},
		{"2024-02-28", "cccccccc-1234-4abc-8def-1234567890ab"},
		{"2024-02-29", "dddddddd-1234-4abc-8def-1234567890ab"},
	} {
		if created, err := store.RecordCompletion(ctx, owner, habit.ID, mark.date, mark.id); !created || err != nil {
			t.Fatalf("record completion: created=%v, err=%v", created, err)
		}
	}
	path := "/v1/habits/" + strings.ToUpper(habit.ID)
	for _, change := range []struct{ date, count string }{
		{"2024-02-27", "2"},
		{"2024-02-28", "4"},
		{"2024-02-28", "3"},
		{"2024-02-28", "3"},
		{"2024-02-29", "null"},
		{"2024-02-29", "null"},
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path+"/goals/"+change.date, "", `{"times_per_day":`+change.count+`}`)
		expectStatus(t, w, http.StatusNoContent)
		if w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected success response: %s (%v)", w.Body, w.Header())
		}
	}
	retroactive := requestWithToken(handler, bearer, http.MethodPut, path+"/goals/2024-02-27", "", `{"times_per_day":9}`)
	if got := decode[apiError](t, retroactive, http.StatusConflict); got.Code != "habit_goal_date_conflict" {
		t.Fatalf("retroactive update = %+v", got)
	}
	history := path + "/history?from=2024-02-26&to=2024-03-01&group_by="
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history+"day", "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-26","first_day":"2024-02-26","last_day":"2024-02-26","completed_count":0,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0},
			{"period_start":"2024-02-27","first_day":"2024-02-27","last_day":"2024-02-27","completed_count":2,"goal_total":"2","days_with_goal":1,"days_meeting_goal":1},
			{"period_start":"2024-02-28","first_day":"2024-02-28","last_day":"2024-02-28","completed_count":1,"goal_total":"3","days_with_goal":1,"days_meeting_goal":0},
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":1,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0},
			{"period_start":"2024-03-01","first_day":"2024-03-01","last_day":"2024-03-01","completed_count":0,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0}]}`)
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history+"week", "", ""),
		`{"group_by":"week","periods":[
			{"period_start":"2024-02-26","first_day":"2024-02-26","last_day":"2024-03-01","completed_count":4,"goal_total":"5","days_with_goal":2,"days_meeting_goal":1}]}`)
	for _, date := range []string{"2024-02-27", "2024-02-28", "2024-02-29"} {
		remaining, err := store.RemainingForDay(ctx, owner, date, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if date == "2024-02-28" {
			if len(remaining.Habits) != 1 || remaining.Habits[0].ID != habit.ID || remaining.Habits[0].RemainingCount != 2 {
				t.Fatalf("remaining on %s = %+v, want two repetitions of %s", date, remaining.Habits, habit.ID)
			}
		} else if len(remaining.Habits) != 0 {
			t.Fatalf("remaining on %s = %+v, want no habits", date, remaining.Habits)
		}
	}
}

func TestHabitGoalValidationAndAccountIsolation(t *testing.T) {
	store, handler, bearer, loginAs := setupHabitHistory(t)
	ctx := t.Context()
	habit, err := store.CreateHabit(ctx, owner, "Прогулка")
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.CreateHabit(ctx, "other-account", "Своя привычка")
	if err != nil {
		t.Fatal(err)
	}
	const date = "2024-02-29"
	path := "/v1/habits/" + habit.ID + "/goals/"
	for _, token := range []string{"", "wrong-token"} {
		expectUnauthorized(t, requestWithToken(handler, token, http.MethodPut, path+date, "", `{"times_per_day":1}`))
	}
	for _, test := range []struct{ token, id string }{
		{bearer, other.ID},
		{loginAs("other-account"), habit.ID},
		{bearer, "00000000-0000-0000-0000-000000000001"},
		{bearer, "bad-id"},
	} {
		w := requestWithToken(handler, test.token, http.MethodPut, "/v1/habits/"+test.id+"/goals/"+date, "", `{"times_per_day":1}`)
		if got := decode[apiError](t, w, http.StatusNotFound); got.Code != "habit_not_found" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected private response: %+v (%v)", got, w.Header())
		}
	}
	for _, test := range []struct{ date, body, field string }{
		{date, "", "body"},
		{date, "null", "body"},
		{date, `{"different":2}`, "body"},
		{date, `{"times_per_day":2} {}`, "body"},
		{date, `{}`, "times_per_day"},
		{date, `{"times_per_day":0}`, "times_per_day"},
		{date, `{"times_per_day":-1}`, "times_per_day"},
		{date, `{"times_per_day":1.5}`, "times_per_day"},
		{date, `{"times_per_day":"2"}`, "times_per_day"},
		{date, `{"times_per_day":9007199254740992}`, "times_per_day"},
		{date, `{"times_per_day":9223372036854775808}`, "times_per_day"},
		{"2024-02-30", `{"times_per_day":1}`, "date"},
		{"2024-2-29", `{"times_per_day":1}`, "date"},
	} {
		w := requestWithToken(handler, bearer, http.MethodPut, path+test.date, "", test.body)
		if got := decode[apiError](t, w, http.StatusBadRequest); got != (apiError{Code: "invalid_request", Field: test.field}) {
			t.Fatalf("date %q and body %q: got %+v, want invalid field %s", test.date, test.body, got, test.field)
		}
	}
	for _, entry := range []struct{ account, id string }{{owner, habit.ID}, {"other-account", other.ID}} {
		goal, err := store.GoalAsOf(ctx, entry.account, entry.id, date)
		if err != nil || goal != nil {
			t.Fatalf("rejected request changed goal for %s: %v, %v", entry.id, goal, err)
		}
	}
	compound, err := store.CreateCompoundHabit(ctx, owner, "Гигиена", date, []string{"Утро", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	w := requestWithToken(handler, bearer, http.MethodPut, "/v1/habits/"+compound.ID+"/goals/"+date, "", `{"times_per_day":null}`)
	if got := decode[apiError](t, w, http.StatusConflict); got.Code != "habit_uses_parts" {
		t.Fatalf("compound goal update = %+v", got)
	}
	goal, err := store.GoalAsOf(ctx, owner, compound.ID, date)
	if err != nil || goal == nil || *goal != 2 {
		t.Fatalf("compound goal changed after rejecting update: %v, %v", goal, err)
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodPut, path+date, "", `{"times_per_day":9007199254740991}`), http.StatusNoContent)
	goal, err = store.GoalAsOf(ctx, owner, habit.ID, date)
	if err != nil || goal == nil || int64(*goal) != maxHabitTimesPerDay {
		t.Fatalf("upper bound did not round-trip: %v, %v", goal, err)
	}
}
