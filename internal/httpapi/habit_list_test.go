package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const habitListPath = "/v1/habits"

func TestHabitListPagesAndOwnership(t *testing.T) {
	_, handler, bearer, loginAs := setupHabitHistory(t)
	const (
		firstID    = "09000000-1234-4abc-8def-1234567890ab"
		foreignID  = "09900000-1234-4abc-8def-1234567890ab"
		compoundID = "0a000000-1234-4abc-8def-1234567890ab"
		lastID     = "f0000000-1234-4abc-8def-1234567890ab"
	)
	for _, test := range []struct{ id, suffix, body string }{
		{lastID, "", `{"name":"Бег"}`},
		{compoundID, "/compound", `{"name":"Зубы","start_date":"9999-12-31","parts":["Утро","Вечер"]}`},
		{firstID, "", simpleHabitTestBody},
	} {
		expectStatus(t, requestWithToken(handler, bearer, http.MethodPut, habitListPath+"/"+test.id+test.suffix, "", test.body), http.StatusCreated)
	}
	otherBearer := loginAs("other-account")
	for _, test := range []struct{ id, name string }{{firstID, "Вода"}, {foreignID, "Чтение"}} {
		path := habitListPath + "/" + test.id
		w := requestWithToken(handler, otherBearer, http.MethodPut, path, "", fmt.Sprintf(`{"name":%q}`, test.name))
		expectSimpleHabit(t, w, http.StatusCreated, test.id, test.name)
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	bearer = loginAs(owner)
	get := func(query string) *httptest.ResponseRecorder {
		return requestWithToken(handler, bearer, http.MethodGet, habitListPath+query, "", "")
	}
	first := habitListEntry{ID: firstID, Name: "Крем для рук", Kind: "simple"}
	compound := habitListEntry{ID: compoundID, Name: "Зубы", Kind: "compound"}
	last := habitListEntry{ID: lastID, Name: "Бег", Kind: "simple"}
	expectHabitList(t, get("?limit=2"), []habitListEntry{first, compound}, new(compoundID))
	expectHabitList(t, get("?limit=2&after="+strings.ToUpper(compoundID)), []habitListEntry{last}, nil)
	expectHabitList(t, get("?limit=2&after="+lastID), nil, nil)
	expectHabitList(t, get("?limit=3"), []habitListEntry{first, compound, last}, nil)
	expectHabitList(t, get("?limit=2&after="+foreignID), []habitListEntry{compound, last}, nil)
	expectHabitList(t, requestWithToken(handler, otherBearer, http.MethodGet, habitListPath, "", ""), []habitListEntry{
		{ID: firstID, Name: "Вода", Kind: "simple"},
		{ID: foreignID, Name: "Чтение", Kind: "simple"},
	}, nil)
	history := habitListPath + "/" + compound.ID + "/history?from=2024-02-29&to=2024-02-29&group_by=day"
	expectHabitHistory(t, requestWithToken(handler, bearer, http.MethodGet, history, "", ""),
		`{"group_by":"day","periods":[
			{"period_start":"2024-02-29","first_day":"2024-02-29","last_day":"2024-02-29","completed_count":0,"goal_total":null,"days_with_goal":0,"days_meeting_goal":0}]}`)
}

func TestHabitListDefaultLimit(t *testing.T) {
	store, handler, bearer, _ := setupHabitHistory(t)
	var entries []habitListEntry
	for index := range 51 {
		id := fmt.Sprintf("%08x-1234-4abc-8def-1234567890ab", index+1)
		const name = "Чтение"
		if _, created, err := store.CreateHabitWithID(t.Context(), owner, id, name); !created || err != nil {
			t.Fatalf("create habit: created=%v, err=%v", created, err)
		}
		entries = append(entries, habitListEntry{ID: id, Name: name, Kind: "simple"})
	}
	view := requestWithToken(handler, bearer, http.MethodGet, habitListPath, "", "")
	expectHabitList(t, view, entries[:50], new(entries[49].ID))
	view = requestWithToken(handler, bearer, http.MethodGet, habitListPath+"?limit=100", "", "")
	expectHabitList(t, view, entries, nil)
}

func TestHabitListValidationAndSession(t *testing.T) {
	_, handler, bearer, _ := setupHabitHistory(t)
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, habitListPath, "", ""))
	expectHabitList(t, requestWithToken(handler, bearer, http.MethodGet, habitListPath+"?limit=1", "", ""), nil, nil)
	for _, test := range []struct{ query, field string }{
		{"?limit=", "limit"},
		{"?limit=0", "limit"},
		{"?limit=101", "limit"},
		{"?limit=1.0", "limit"},
		{"?limit=1&l%69mit=1", "limit"},
		{"?after", "after"},
		{"?after=bad-id", "after"},
		{"?after=" + simpleHabitTestID + "&aft%65r=" + simpleHabitTestID, "after"},
		{"?after=%ZZ", "query"},
		{"?limit=1;after=" + simpleHabitTestID, "query"},
	} {
		w := requestWithToken(handler, bearer, http.MethodGet, habitListPath+test.query, "", "")
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodGet, habitListPath, "", ""))
}

func expectHabitList(t *testing.T, response *httptest.ResponseRecorder, entries []habitListEntry, after *string) {
	t.Helper()
	items := make([]any, len(entries))
	for i, entry := range entries {
		items[i] = map[string]any{"id": entry.ID, "name": entry.Name, "kind": entry.Kind}
	}
	want := map[string]any{"habits": items, "next_after": nil}
	if after != nil {
		want["next_after"] = *after
	}
	got := decode[map[string]any](t, response, http.StatusOK)
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("habit page = %#v, want %#v", got, want)
	}
}
