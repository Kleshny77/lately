package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"lately/internal/accounts"
	"lately/internal/wellbeing"
)

const wellbeingTestDate = "2024-02-29"
const wellbeingMorningID = "f2345678-1234-4abc-8def-1234567890ab"
const wellbeingEveningID = "12345678-1234-4abc-8def-1234567890ab"

type expectedWellbeingEntry struct {
	ID     string `json:"id"`
	Mood   *int   `json:"mood"`
	Energy *int   `json:"energy"`
}

type expectedWellbeingDay struct {
	Date      string                   `json:"date"`
	Entries   []expectedWellbeingEntry `json:"entries"`
	NextAfter *string                  `json:"next_after"`
}

func TestWellbeingKeepsSeparateMarksInAddingOrder(t *testing.T) {
	handler, loginAs := setupWellbeingHTTP(t)
	bearer, other := loginAs(owner), loginAs("other-account")
	morning := expectedWellbeingEntry{ID: wellbeingMorningID, Energy: new(4)}
	evening := expectedWellbeingEntry{ID: wellbeingEveningID, Mood: new(8), Energy: new(7)}
	day := wellbeingDayPath(wellbeingTestDate)
	put := func(token, date, id, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPut, wellbeingDayPath(date)+"/entries/"+id, "", body)
	}
	get := func(token, path string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodGet, path, "", "")
	}

	expectWellbeingEntry(t, put(bearer, wellbeingTestDate, morning.ID, `{"energy":4}`), http.StatusCreated, morning)
	expectWellbeingDay(t, get(bearer, day), wellbeingTestDate, []expectedWellbeingEntry{morning}, nil)
	expectWellbeingEntry(t, put(bearer, wellbeingTestDate, evening.ID, `{"mood":8,"energy":7}`), http.StatusCreated, evening)
	expectWellbeingEntry(t, put(bearer, wellbeingTestDate, morning.ID, `{"mood":null,"energy":4}`), http.StatusOK, morning)
	expectWellbeingDay(t, get(bearer, day+"?limit=1"), wellbeingTestDate, []expectedWellbeingEntry{morning}, &morning.ID)
	expectWellbeingDay(t, get(bearer, day+"?limit=1&after="+morning.ID), wellbeingTestDate, []expectedWellbeingEntry{evening}, nil)
	expectWellbeingDay(t, get(bearer, day+"?after="+evening.ID), wellbeingTestDate, []expectedWellbeingEntry{}, nil)

	for _, response := range []*httptest.ResponseRecorder{
		put(bearer, wellbeingTestDate, morning.ID, `{"energy":5}`),
		put(bearer, "2024-03-01", morning.ID, `{"energy":4}`),
	} {
		got := decode[map[string]string](t, response, http.StatusConflict)
		if got["code"] != "wellbeing_entry_id_reused" {
			t.Fatalf("unexpected conflict: %v", got)
		}
	}
	expectWellbeingDay(t, get(bearer, wellbeingDayPath("2024-03-01")), "2024-03-01", []expectedWellbeingEntry{}, nil)
	expectWellbeingDay(t, get(other, day), wellbeingTestDate, []expectedWellbeingEntry{}, nil)
	expectStatus(t, get(other, day+"?after="+evening.ID), http.StatusBadRequest)
	otherMark := expectedWellbeingEntry{ID: morning.ID, Mood: new(1)}
	expectWellbeingEntry(t, put(other, wellbeingTestDate, morning.ID, `{"mood":1}`), http.StatusCreated, otherMark)
	expectWellbeingDay(t, get(other, day), wellbeingTestDate, []expectedWellbeingEntry{otherMark}, nil)
	expectWellbeingDay(t, get(bearer, day), wellbeingTestDate, []expectedWellbeingEntry{morning, evening}, nil)
}

func TestWellbeingRequiresValidScoresAndSession(t *testing.T) {
	handler, loginAs := setupWellbeingHTTP(t)
	bearer := loginAs(owner)
	day := wellbeingDayPath(wellbeingTestDate)
	path := day + "/entries/" + wellbeingMorningID
	for _, body := range []string{
		`{}`, `null`, `{"mood":null,"energy":null}`, `{"energy":0}`, `{"mood":11,"energy":5}`,
		`{"mood":4.5}`, `{"mood":"4"}`, `{"mood":false}`, `{"energy":7,"energy":7}`,
		`{"Energy":7}`, `{"energy":7,"account_id":"other-account"}`, `{"energy":7}{}`,
	} {
		expectStatus(t, requestWithToken(handler, bearer, http.MethodPut, path, "", body), http.StatusBadRequest)
	}
	for _, invalidPath := range []string{wellbeingDayPath("2024-02-30") + "/entries/" + wellbeingMorningID, day + "/entries/bad-id"} {
		expectStatus(t, requestWithToken(handler, bearer, http.MethodPut, invalidPath, "", `{"energy":10}`), http.StatusBadRequest)
	}
	for _, suffix := range []string{"?limit=0", "?limit=101", "?after=bad-id", "?after=x&after=y"} {
		expectStatus(t, requestWithToken(handler, bearer, http.MethodGet, day+suffix, "", ""), http.StatusBadRequest)
	}
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPut, path, "", `{"mood":10}`))
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, day, "", ""))
	expectWellbeingDay(t, requestWithToken(handler, bearer, http.MethodGet, day, "", ""),
		wellbeingTestDate, []expectedWellbeingEntry{}, nil)
}

func TestWellbeingConcurrentReplaySavesOnce(t *testing.T) {
	handler, loginAs := setupWellbeingHTTP(t)
	bearer := loginAs(owner)
	day := wellbeingDayPath(wellbeingTestDate)
	path := day + "/entries/" + wellbeingMorningID
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			results <- requestWithToken(handler, bearer, http.MethodPut, path, "", `{"energy":10}`)
		}()
	}
	close(start)
	created, replayed := <-results, <-results
	if replayed.Code == http.StatusCreated {
		created, replayed = replayed, created
	}
	want := expectedWellbeingEntry{ID: wellbeingMorningID, Energy: new(10)}
	expectWellbeingEntry(t, created, http.StatusCreated, want)
	expectWellbeingEntry(t, replayed, http.StatusOK, want)
	expectWellbeingDay(t, requestWithToken(handler, bearer, http.MethodGet, day, "", ""),
		wellbeingTestDate, []expectedWellbeingEntry{want}, nil)
}

func setupWellbeingHTTP(t *testing.T) (http.Handler, func(string) string) {
	t.Helper()
	nutritionStore, pool := openStore(t, testDatabase(t))
	store := wellbeing.NewStore(pool)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	const credential = "synthetic-wellbeing-credential"
	verifier, err := accounts.NewDevVerifier(credential)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithWellbeing(nutritionStore, accounts.NewService(pool, verifier, owner), nil, nil, store)
	loginAs := func(account string) string {
		t.Helper()
		session, err := accounts.NewService(pool, verifier, account).Login(t.Context(), credential)
		if err != nil {
			t.Fatal(err)
		}
		return session.AccessToken
	}
	return handler, loginAs
}

func wellbeingDayPath(date string) string {
	return "/v1/wellbeing/days/" + date
}

func expectWellbeingEntry(t *testing.T, response *httptest.ResponseRecorder, status int, want expectedWellbeingEntry) {
	t.Helper()
	got := decode[expectedWellbeingEntry](t, response, status)
	shape := decode[map[string]any](t, response, status)
	if !reflect.DeepEqual(got, want) || len(shape) != 3 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("wellbeing entry = %+v (%v), want %+v", got, shape, want)
	}
	if _, ok := shape["mood"]; !ok {
		t.Fatal("wellbeing entry has no mood field")
	}
	if _, ok := shape["energy"]; !ok {
		t.Fatal("wellbeing entry has no energy field")
	}
}

func expectWellbeingDay(t *testing.T, response *httptest.ResponseRecorder, date string, entries []expectedWellbeingEntry, after *string) {
	t.Helper()
	got := decode[expectedWellbeingDay](t, response, http.StatusOK)
	want := expectedWellbeingDay{Date: date, Entries: entries, NextAfter: after}
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("wellbeing day = %+v, want %+v", got, want)
	}
}
