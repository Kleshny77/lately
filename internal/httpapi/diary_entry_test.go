package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/diary"
)

func TestDiaryEntryWritePreservesOriginalOnReplay(t *testing.T) {
	_, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	original := diary.Entry{
		ID: diaryTestID, Date: diaryTestDay, Transcript: "\ufeff  Начало ☀️.\r\nКонец\t ",
		Events: []string{" Повтор\t", "Ещё\r\nстрока", " Повтор\t", ""},
	}
	body := diaryEntryBody(t, original.Transcript, original.Events)
	path := diaryEntryPath(original.Date, original.ID)
	put := func(token, path, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPut, path, "", body)
	}
	expectDiaryEntryWritten(t, put(bearer, path, body), http.StatusCreated, original)
	const clarification = " Уточнение\n "
	clarified := put(bearer, diaryClarificationPath(original.Date, original.ID, firstClarificationID), clarificationBody(t, clarification))
	expectDiaryClarificationAccepted(t, clarified, http.StatusCreated)
	upperPath := diaryEntryPath(original.Date, strings.ToUpper(original.ID))
	expectDiaryEntryWritten(t, put(bearer, upperPath, body), http.StatusOK, original)
	for _, response := range []*httptest.ResponseRecorder{
		put(bearer, diaryEntryPath("2024-03-01", original.ID), body),
		put(bearer, path, diaryEntryBody(t, strings.TrimSpace(original.Transcript), original.Events)),
		put(bearer, path, diaryEntryBody(t, original.Transcript, []string{original.Events[1], original.Events[0], original.Events[2], ""})),
	} {
		got := decode[map[string]string](t, response, http.StatusConflict)
		if !reflect.DeepEqual(got, map[string]string{"code": "diary_entry_id_reused"}) || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected diary conflict: %v", got)
		}
	}

	otherBearer := loginAs("other-account")
	other := diary.Entry{ID: original.ID, Date: original.Date, Transcript: "", Events: []string{}}
	expectDiaryEntryWritten(t, put(otherBearer, path, diaryEntryBody(t, other.Transcript, other.Events)), http.StatusCreated, other)
	original.Events = append(original.Events, clarification)
	for _, fixture := range []struct {
		bearer string
		entry  diary.Entry
		title  *string
	}{{bearer, original, new("Ещё строка")}, {otherBearer, other, nil}} {
		page := requestWithToken(handler, fixture.bearer, http.MethodGet, diaryTestPath, "", "")
		expectDiaryDay(t, page, fixture.entry.Date, []diary.Entry{fixture.entry}, nil, fixture.title)
	}
}

func TestDiaryEntryWriteRequiresSessionAndValidInput(t *testing.T) {
	_, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	revoked := loginAs(owner)
	expectStatus(t, requestWithToken(handler, revoked, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	put := func(token, path, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPut, path, "", body)
	}
	for _, token := range []string{"", revoked} {
		expectUnauthorized(t, put(token, diaryEntryPath("bad-date", "bad-entry"), "{"))
	}

	path := diaryEntryPath(diaryTestDay, diaryTestID)
	for _, test := range []struct{ path, field string }{
		{diaryEntryPath("2024-02-30", diaryTestID), "date"},
		{diaryEntryPath(diaryTestDay, "bad-id"), "entry_id"},
	} {
		expectDiaryEntryInvalid(t, put(bearer, test.path, `{"transcript":"","events":[]}`), test.field)
	}
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{`{"transcript":"","events":[],"account_id":"other-account"}`, "body"},
		{`{"transcript":"","tr\u0061nscript":"","events":[]}`, "body"},
		{`{"transcript":"","events":[],"events":[]}`, "body"},
		{`{"transcript":"","events":[]} {}`, "body"},
		{`{"transcript":"` + "\xff" + `","events":[]}`, "body"},
		{`{"transcript":"","events":[]}` + strings.Repeat(" ", diaryEntryBodyLimitBytes), "body"},
		{`{"events":[]}`, "transcript"},
		{`{"transcript":null,"events":[]}`, "transcript"},
		{`{"transcript":1,"events":[]}`, "transcript"},
		{`{"transcript":"\ud800","events":[]}`, "transcript"},
		{`{"transcript":"\u0000","events":[]}`, "transcript"},
		{`{"transcript":""}`, "events"},
		{`{"transcript":"","events":null}`, "events"},
		{`{"transcript":"","events":""}`, "events"},
		{`{"transcript":"","events":[null]}`, "events"},
		{`{"transcript":"","events":[false]}`, "events"},
		{`{"transcript":"","events":["\udc00"]}`, "events"},
		{`{"transcript":"","events":["\u0000"]}`, "events"},
	} {
		expectDiaryEntryInvalid(t, put(bearer, path, test.body), test.field)
	}

	body := `{"events":["  \uD83D\uDE00 ","\\ud800"],"transcript":"\ufffd\r\n\t"}`
	body += strings.Repeat(" ", diaryEntryBodyLimitBytes-len(body))
	want := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Transcript: "\ufffd\r\n\t", Events: []string{"  😀 ", "\\ud800"}}
	expectDiaryEntryWritten(t, put(bearer, path, body), http.StatusCreated, want)
}

func TestDiaryEntryWriteConcurrentReplay(t *testing.T) {
	_, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	entry := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Transcript: "Запись", Events: []string{"Событие"}}
	body := diaryEntryBody(t, entry.Transcript, entry.Events)
	path := diaryEntryPath(entry.Date, entry.ID)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			results <- requestWithToken(handler, bearer, http.MethodPut, path, "", body)
		}()
	}
	close(start)
	created, replayed := <-results, <-results
	if replayed.Code == http.StatusCreated {
		created, replayed = replayed, created
	}
	expectDiaryEntryWritten(t, created, http.StatusCreated, entry)
	expectDiaryEntryWritten(t, replayed, http.StatusOK, entry)
	page := requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", "")
	expectDiaryDay(t, page, entry.Date, []diary.Entry{entry}, nil, new("Событие"))
}

func diaryEntryPath(date, id string) string {
	return "/v1/diary/days/" + date + "/entries/" + id
}

func diaryEntryBody(t *testing.T, transcript string, events []string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"transcript": transcript, "events": events})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func expectDiaryEntryWritten(t *testing.T, response *httptest.ResponseRecorder, status int, entry diary.Entry) {
	t.Helper()
	want := diaryDayEntry{ID: entry.ID, Transcript: entry.Transcript, Events: entry.Events}
	got := decode[diaryDayEntry](t, response, status)
	shape := decode[map[string]json.RawMessage](t, response, status)
	if response.Header().Get("Cache-Control") != "no-store" || len(shape) != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("saved diary entry = %+v, want %+v", got, want)
	}
}

func expectDiaryEntryInvalid(t *testing.T, response *httptest.ResponseRecorder, field string) {
	t.Helper()
	want := map[string]string{"code": "invalid_request", "field": field}
	got := decode[map[string]string](t, response, http.StatusBadRequest)
	if response.Header().Get("Cache-Control") != "no-store" || !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid diary entry response = %v, want %v", got, want)
	}
}
