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

func TestDiaryDayTitleWriteUsesOwnerAndReplaysCurrentText(t *testing.T) {
	store, pool, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	const otherAccount = "other-account"
	otherBearer := loginAs(otherAccount)
	const initial = "Забрал книги в библиотеке"
	entry := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Events: []string{initial}}
	recordDiaryFixture(t, store, owner, entry)

	for _, missing := range []struct{ bearer, date string }{{otherBearer, entry.Date}, {bearer, "2024-03-01"}} {
		response := putDiaryDayTitle(t, handler, missing.bearer, missing.date, "Недоступное название")
		if got := decode[map[string]string](t, response, http.StatusNotFound); !reflect.DeepEqual(got, map[string]string{"code": "diary_day_not_found"}) ||
			response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected missing-day response: %v", got)
		}
	}
	var titleRows int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM diary_day_titles").Scan(&titleRows); err != nil || titleRows != 1 {
		t.Fatalf("missing days created title state: rows=%d, err=%v", titleRows, err)
	}

	// The first response can be lost after changing the source from automatic to manual.
	_ = putDiaryDayTitle(t, handler, bearer, entry.Date, initial)
	expectManualDayTitle(t, store, owner, entry.Date, initial, 2)
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, bearer, entry.Date, initial), initial)
	expectManualDayTitle(t, store, owner, entry.Date, initial, 2)

	const replacement = "  Моя формулировка 📚\r\n "
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, bearer, entry.Date, replacement), replacement)
	expectManualDayTitle(t, store, owner, entry.Date, replacement, 3)
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, bearer, entry.Date, initial), initial)
	expectManualDayTitle(t, store, owner, entry.Date, initial, 4)

	otherEntry := diary.Entry{ID: entry.ID, Date: entry.Date}
	recordDiaryFixture(t, store, otherAccount, otherEntry)
	const otherTitle = "Название второго аккаунта"
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, otherBearer, entry.Date, otherTitle), otherTitle)
	expectManualDayTitle(t, store, otherAccount, entry.Date, otherTitle, 1)
	own := requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", "")
	foreign := requestWithToken(handler, otherBearer, http.MethodGet, diaryTestPath, "", "")
	expectDiaryDay(t, own, entry.Date, []diary.Entry{entry}, nil, new(initial))
	expectDiaryDay(t, foreign, entry.Date, []diary.Entry{otherEntry}, nil, new(otherTitle))
}

func TestDiaryDayTitleWriteRequiresSessionAndStrictText(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	revoked := loginAs(owner)
	recordDiaryFixture(t, store, owner, diary.Entry{ID: diaryTestID, Date: diaryTestDay})
	expectStatus(t, requestWithToken(handler, revoked, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	for _, token := range []string{"", revoked} {
		response := requestWithToken(handler, token, http.MethodPut, diaryDayTitlePath("bad-date"), "", "{")
		expectUnauthorized(t, response)
	}
	wrongDate := requestWithToken(handler, bearer, http.MethodPut, diaryDayTitlePath("2024-02-30"), "", `{"title":"Текст"}`)
	expectDiaryEntryInvalid(t, wrongDate, "date")
	path := diaryDayTitlePath(diaryTestDay)
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{`{}`, "body"},
		{`{"Title":"Текст"}`, "body"},
		{`{"title":"Текст","account_id":"other-account"}`, "body"},
		{`{"title":"Текст","titl\u0065":"Другой"}`, "body"},
		{`{"title":"Текст"} {}`, "body"},
		{`{"title":"` + "\xff" + `"}`, "body"},
		{`{"title":"Текст"}` + strings.Repeat(" ", diaryDayTitleBodyLimitBytes), "body"},
		{`{"title":null}`, "title"},
		{`{"title":false}`, "title"},
		{`{"title":{"nested":"\ud800"}}`, "title"},
		{`{"title":["\udc00"]}`, "title"},
		{`{"title":""}`, "title"},
		{`{"title":" \t\u2003"}`, "title"},
		{`{"title":"\u0000"}`, "title"},
		{`{"title":"\ud800"}`, "title"},
		{`{"title":"\udc00"}`, "title"},
	} {
		response := requestWithToken(handler, bearer, http.MethodPut, path, "", test.body)
		expectDiaryEntryInvalid(t, response, test.field)
	}

	body := `{"title":"  \uD83D\uDE00 \ufffd \\ud800\r\n "}`
	body += strings.Repeat(" ", diaryDayTitleBodyLimitBytes-len(body))
	const accepted = "  😀 \ufffd \\ud800\r\n "
	expectDiaryDayTitleResponse(t, requestWithToken(handler, bearer, http.MethodPut, path, "", body), accepted)
	expectManualDayTitle(t, store, owner, diaryTestDay, accepted, 1)
}

func TestDiaryDayTitleWriteConcurrentEqualTexts(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	recordDiaryFixture(t, store, owner, diary.Entry{ID: diaryTestID, Date: diaryTestDay})
	path := diaryDayTitlePath(diaryTestDay)
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			responses <- requestWithToken(handler, bearer, http.MethodPut, path, "", `{"title":"Одно название"}`)
		}()
	}
	close(start)
	for range 2 {
		expectDiaryDayTitleResponse(t, <-responses, "Одно название")
	}
	expectManualDayTitle(t, store, owner, diaryTestDay, "Одно название", 1)
}

func diaryDayTitlePath(date string) string {
	return "/v1/diary/days/" + date + "/title"
}

func putDiaryDayTitle(t *testing.T, handler http.Handler, bearer, date, title string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"title": title})
	if err != nil {
		t.Fatal(err)
	}
	return requestWithToken(handler, bearer, http.MethodPut, diaryDayTitlePath(date), "", string(body))
}

func expectDiaryDayTitleResponse(t *testing.T, response *httptest.ResponseRecorder, title string) {
	t.Helper()
	got := decode[map[string]string](t, response, http.StatusOK)
	if !reflect.DeepEqual(got, map[string]string{"title": title}) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected saved-title response: %v", got)
	}
}

func expectManualDayTitle(t *testing.T, store *diary.Store, account, date, title string, revision int64) {
	t.Helper()
	state, err := store.DayTitle(t.Context(), account, date)
	want := diary.DayTitle{Revision: revision, Title: new(title), Source: new(diary.DayTitleSourceManual)}
	if err != nil || !reflect.DeepEqual(state, want) {
		t.Fatalf("stored manual title: %+v, err=%v, want %+v", state, err, want)
	}
}
