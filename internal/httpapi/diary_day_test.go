package httpapi

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/accounts"
	"lately/internal/diary"
)

const (
	diaryTestDay  = "2024-02-29"
	diaryTestPath = "/v1/diary/days/" + diaryTestDay
	diaryTestID   = "a2345678-1234-4abc-8def-1234567890ab"
)

func TestDiaryDayPagesAndOwnership(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	first := diary.Entry{
		ID: diaryTestID, Date: diaryTestDay, Transcript: "\ufeff  Гулял ☀️.\r\nЧитал.  ",
		Events: []string{" Гулял ", "Читал\n«Книгу».", " Гулял "},
	}
	last := diary.Entry{
		ID: "c2345678-1234-4abc-8def-1234567890ab", Date: diaryTestDay, Transcript: "Без событий.\n",
	}
	anotherDay := diary.Entry{
		ID: "d2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Transcript: "Следующий день",
	}
	sameID := diary.Entry{ID: first.ID, Date: diaryTestDay, Transcript: "Тот же UUID в другом аккаунте"}
	foreignCursor := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: diaryTestDay, Transcript: "Чужая запись"}
	for _, entry := range []diary.Entry{last, anotherDay, first} {
		recordDiaryFixture(t, store, owner, entry)
	}
	for _, entry := range []diary.Entry{sameID, foreignCursor} {
		recordDiaryFixture(t, store, "other-account", entry)
	}
	const title = "Читал «Книгу»"
	const otherTitle = "  Заголовок другого аккаунта\n "
	if _, err := store.SaveManualDayTitle(t.Context(), "other-account", diaryTestDay, otherTitle); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		return requestWithToken(handler, bearer, http.MethodGet, path, "", "")
	}

	expectDiaryDay(t, get(diaryTestPath+"?limit=1&account_id=other-account"), diaryTestDay, []diary.Entry{first}, new(first.ID), new(title))
	expectDiaryDay(t, get(diaryTestPath+"?limit=1&after="+strings.ToUpper(first.ID)), diaryTestDay, []diary.Entry{last}, nil, new(title))
	expectDiaryDay(t, get(diaryTestPath+"?limit=1&after="+foreignCursor.ID), diaryTestDay, []diary.Entry{last}, nil, new(title))
	expectDiaryDay(t, get(diaryTestPath+"?limit=1&after="+last.ID), diaryTestDay, nil, nil, new(title))
	expectDiaryDay(t, get(diaryTestPath+"?limit=2"), diaryTestDay, []diary.Entry{first, last}, nil, new(title))
	expectDiaryDay(t, get("/v1/diary/days/2024-03-01"), anotherDay.Date, []diary.Entry{anotherDay}, nil, nil)
	expectDiaryDay(t, get("/v1/diary/days/2024-02-28"), "2024-02-28", nil, nil, nil)
	otherBearer := loginAs("other-account")
	otherDay := requestWithToken(handler, otherBearer, http.MethodGet, diaryTestPath+"?account_id="+owner, "", "")
	expectDiaryDay(t, otherDay, diaryTestDay, []diary.Entry{sameID, foreignCursor}, nil, new(otherTitle))

	snapshot := decode[map[string]any](t, get("/v1/sync/snapshot"), http.StatusOK)
	if !reflect.DeepEqual(snapshot, map[string]any{"cursor": "0", "meals": []any{}}) {
		t.Fatalf("unexpected meal snapshot: %#v", snapshot)
	}
}

func TestDiaryDayDefaultLimit(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	var entries []diary.Entry
	for index := range 21 {
		entry := diary.Entry{ID: fmt.Sprintf("%08x-1234-4abc-8def-1234567890ab", index+1), Date: diaryTestDay, Transcript: "Тест"}
		recordDiaryFixture(t, store, owner, entry)
		entries = append(entries, entry)
	}
	response := requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", "")
	expectDiaryDay(t, response, diaryTestDay, entries[:20], new(entries[19].ID), nil)
	response = requestWithToken(handler, bearer, http.MethodGet, diaryTestPath+"?limit=100", "", "")
	expectDiaryDay(t, response, diaryTestDay, entries, nil, nil)
}

func TestDiaryDaySessionScopeAndRequestValidation(t *testing.T) {
	store, pool, handler, loginAs := setupDiaryDayHTTP(t)
	record := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Transcript: "Синтетическая заметка владельца"}
	recordDiaryFixture(t, store, owner, record)

	bearer := loginAs(owner)
	second := loginAs(owner)
	expired := loginAs(owner)
	hash := sha256.Sum256([]byte(expired))
	result, err := pool.Exec(t.Context(), `UPDATE account_sessions SET issued_at = now() - interval '2 minutes',
		expires_at = now() - interval '1 minute' WHERE token_hash = $1`, hash[:])
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("expire fixture session: %s, %v", result, err)
	}
	for _, accessToken := range []string{"", "wrong-token", expired} {
		w := requestWithToken(handler, accessToken, http.MethodGet, "/v1/diary/days/bad-day?after=%ZZ", "", "")
		expectUnauthorized(t, w)
		if strings.Contains(w.Body.String(), record.Transcript) {
			t.Fatal("the authorization error exposed the entry")
		}
	}
	queryToken := httptest.NewRequest(http.MethodGet, diaryTestPath+"?access_token="+bearer, nil)
	cookieToken := httptest.NewRequest(http.MethodGet, diaryTestPath, nil)
	cookieToken.AddCookie(&http.Cookie{Name: "session", Value: bearer})
	duplicate := httptest.NewRequest(http.MethodGet, diaryTestPath, nil)
	duplicate.Header.Add("Authorization", "Bearer "+bearer)
	duplicate.Header.Add("Authorization", "Bearer "+second)
	badScheme := httptest.NewRequest(http.MethodGet, diaryTestPath, nil)
	badScheme.Header.Set("Authorization", "Basic "+bearer)
	for _, r := range []*http.Request{queryToken, cookieToken, duplicate, badScheme} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		expectUnauthorized(t, w)
	}

	for _, test := range []struct{ path, field string }{
		{"/v1/diary/days/2024-02-30", "date"},
		{"/v1/diary/days/2024-2-29", "date"},
		{diaryTestPath + "?after=", "after"},
		{diaryTestPath + "?after=not-a-uuid", "after"},
		{diaryTestPath + "?after=" + diaryTestID + "&aft%65r=" + diaryTestID, "after"},
		{diaryTestPath + "?limit=", "limit"},
		{diaryTestPath + "?limit=0", "limit"},
		{diaryTestPath + "?limit=101", "limit"},
		{diaryTestPath + "?limit=1&l%69mit=1", "limit"},
		{diaryTestPath + "?after=%ZZ", "query"},
		{diaryTestPath + "?limit=1;after=" + diaryTestID, "query"},
	} {
		w := requestWithToken(handler, bearer, http.MethodGet, test.path, "", "")
		expectHabitCompletionError(t, w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: test.field})
	}
	expectDiaryDay(t, requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", ""), diaryTestDay, []diary.Entry{record}, nil, nil)
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", ""))
	expectDiaryDay(t, requestWithToken(handler, second, http.MethodGet, diaryTestPath, "", ""), diaryTestDay, []diary.Entry{record}, nil, nil)
}

func TestDiaryDayTitleFollowsClarificationAndPreservesManualTitle(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	ctx := t.Context()
	yesterday := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Events: []string{"Встреча с командой"}}
	today := diary.Entry{ID: "c2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Events: []string{"Забрал книги в библиотеке"}}
	recordDiaryFixture(t, store, owner, yesterday)
	recordDiaryFixture(t, store, owner, today)
	get := func(date string) *httptest.ResponseRecorder {
		return requestWithToken(handler, bearer, http.MethodGet, "/v1/diary/days/"+date, "", "")
	}
	clarify := func(id, event string) {
		t.Helper()
		path := diaryClarificationPath(yesterday.Date, yesterday.ID, id)
		response := requestWithToken(handler, bearer, http.MethodPut, path, "", clarificationBody(t, event))
		expectDiaryClarificationAccepted(t, response, http.StatusCreated)
		yesterday.Events = append(yesterday.Events, event)
	}

	expectDiaryDay(t, get(yesterday.Date), yesterday.Date, []diary.Entry{yesterday}, nil, new("Встреча с командой"))
	expectDiaryDay(t, get(today.Date), today.Date, []diary.Entry{today}, nil, new("Забрал книги в библиотеке"))
	clarify(firstClarificationID, "Тренировка в парке")
	expectDiaryDay(t, get(yesterday.Date), yesterday.Date, []diary.Entry{yesterday}, nil, new("Встреча с командой · Тренировка в парке"))
	expectDiaryDay(t, get(today.Date), today.Date, []diary.Entry{today}, nil, new("Забрал книги в библиотеке"))

	beforeManual, err := store.DayTitle(ctx, owner, yesterday.Date)
	if err != nil {
		t.Fatal(err)
	}
	const manual = "  Моё название\r\n "
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, bearer, yesterday.Date, manual), manual)
	clarify(secondClarificationID, "Подготовил созвон")
	late := diary.Entry{ID: "f2345678-1234-4abc-8def-1234567890ab", Date: yesterday.Date, Events: []string{"Подвёл итог встречи"}}
	created := requestWithToken(handler, bearer, http.MethodPut, diaryEntryPath(late.Date, late.ID), "",
		diaryEntryBody(t, late.Transcript, late.Events))
	expectDiaryEntryWritten(t, created, http.StatusCreated, late)
	if applied, err := store.ApplyAutomaticDayTitle(ctx, owner, yesterday.Date, beforeManual.Revision, "Запоздалое название"); err != nil || applied {
		t.Fatalf("apply stale automatic title: applied=%t, err=%v", applied, err)
	}
	expectDiaryDay(t, get(yesterday.Date), yesterday.Date, []diary.Entry{yesterday, late}, nil, new(manual))
	expectDiaryDay(t, get(today.Date), today.Date, []diary.Entry{today}, nil, new("Забрал книги в библиотеке"))
}

func setupDiaryDayHTTP(t *testing.T) (*diary.Store, *pgxpool.Pool, http.Handler, func(string) string) {
	t.Helper()
	nutritionStore, pool := openStore(t, testDatabase(t))
	store := diary.NewStore(pool)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	const credential = "synthetic-diary-credential"
	verifier, err := accounts.NewDevVerifier(credential)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithDiary(nutritionStore, accounts.NewService(pool, verifier, owner), nil, store)
	loginAs := func(account string) string {
		t.Helper()
		session, err := accounts.NewService(pool, verifier, account).Login(t.Context(), credential)
		if err != nil {
			t.Fatal(err)
		}
		return session.AccessToken
	}
	return store, pool, handler, loginAs
}

func recordDiaryFixture(t *testing.T, store *diary.Store, account string, entry diary.Entry) {
	t.Helper()
	if _, created, err := store.RecordEntry(t.Context(), account, entry); err != nil || !created {
		t.Fatalf("record fixture: created=%t, err=%v", created, err)
	}
}

func expectDiaryDay(t *testing.T, response *httptest.ResponseRecorder, date string, entries []diary.Entry, after, title *string) {
	t.Helper()
	items := make([]any, len(entries))
	for i, entry := range entries {
		events := make([]any, len(entry.Events))
		for j, event := range entry.Events {
			events[j] = event
		}
		items[i] = map[string]any{"id": entry.ID, "transcript": entry.Transcript, "events": events}
	}
	want := map[string]any{"date": date, "entries": items, "next_after": nil}
	if after != nil {
		want["next_after"] = *after
	}
	if title != nil {
		want["title"] = *title
	}
	got := decode[map[string]any](t, response, http.StatusOK)
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diary page = %#v, want %#v", got, want)
	}
}
