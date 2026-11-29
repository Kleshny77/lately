package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/diary"
)

const (
	firstClarificationID  = "b1a23456-1234-4abc-8def-1234567890ab"
	secondClarificationID = "c1a23456-1234-4abc-8def-1234567890ab"
)

func TestDiaryClarificationAppendsInOrderAndReplays(t *testing.T) {
	store, pool, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	otherBearer := loginAs("other-account")
	original := diary.Entry{
		ID: diaryTestID, Date: diaryTestDay, Transcript: "\ufeff  Исходная запись\r\n ",
		Events: []string{"Начало", "Начало"},
	}
	today := diary.Entry{
		ID: "d2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Transcript: "Следующий день",
	}
	foreign := diary.Entry{ID: original.ID, Date: original.Date, Transcript: "Своя запись второго аккаунта"}
	recordDiaryFixture(t, store, owner, original)
	recordDiaryFixture(t, store, owner, today)
	recordDiaryFixture(t, store, "other-account", foreign)

	firstEvent := "  Вернулся к книге 📚\r\nПозже.  "
	secondEvent := "Позвонил другу"
	record := func(token, date, entryID, clarificationID, event string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPut,
			diaryClarificationPath(date, entryID, clarificationID), "", clarificationBody(t, event))
	}
	expectDiaryClarificationAccepted(t, record(bearer, original.Date, original.ID, firstClarificationID, firstEvent), http.StatusCreated)
	expectDiaryClarificationAccepted(t, record(bearer, original.Date, original.ID, secondClarificationID, secondEvent), http.StatusCreated)
	expectDiaryClarificationAccepted(t, record(bearer, original.Date, strings.ToUpper(original.ID),
		strings.ToUpper(firstClarificationID), firstEvent), http.StatusNoContent)

	for _, response := range []*httptest.ResponseRecorder{
		record(bearer, original.Date, original.ID, firstClarificationID, strings.TrimSpace(firstEvent)),
		record(bearer, today.Date, today.ID, firstClarificationID, firstEvent),
	} {
		expectDiaryClarificationError(t, response, http.StatusConflict, apiError{Code: "clarification_id_reused"})
	}
	for _, response := range []*httptest.ResponseRecorder{
		record(bearer, today.Date, original.ID, firstClarificationID, firstEvent),
		record(otherBearer, today.Date, today.ID, firstClarificationID, firstEvent),
		record(bearer, today.Date, "e2345678-1234-4abc-8def-1234567890ab", firstClarificationID, firstEvent),
	} {
		expectDiaryClarificationError(t, response, http.StatusNotFound, apiError{Code: "diary_entry_not_found"})
	}
	expectDiaryClarificationAccepted(t, record(otherBearer, foreign.Date, foreign.ID, firstClarificationID, "Событие второго аккаунта"), http.StatusCreated)

	want := original
	want.Events = append(slices.Clone(original.Events), firstEvent, secondEvent)
	foreign.Events = []string{"Событие второго аккаунта"}
	get := func(token, date string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodGet, "/v1/diary/days/"+date, "", "")
	}
	expectDiaryDay(t, get(bearer, original.Date), original.Date, []diary.Entry{want}, nil, new("Вернулся к книге 📚 Позже · Позвонил другу"))
	expectDiaryDay(t, get(bearer, today.Date), today.Date, []diary.Entry{today}, nil, nil)
	expectDiaryDay(t, get(otherBearer, foreign.Date), foreign.Date, []diary.Entry{foreign}, nil, new("Событие второго аккаунта"))

	reopenedPool, err := pgxpool.NewWithConfig(t.Context(), pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedPool.Close()
	reopened := diary.NewStore(reopenedPool)
	if err := reopened.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	entry, err := reopened.Entry(t.Context(), owner, original.Date, original.ID)
	if err != nil || !reflect.DeepEqual(entry, want) {
		t.Fatalf("read reopened diary entry: %+v, %v", entry, err)
	}
	saved, created, err := reopened.RecordEntry(t.Context(), owner, original)
	if err != nil || created || !reflect.DeepEqual(saved, original) {
		t.Fatalf("replay original diary entry: %+v, created=%t, err=%v", saved, created, err)
	}
}

func TestDiaryClarificationRequiresSessionAndValidBody(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	original := diary.Entry{ID: diaryTestID, Date: diaryTestDay, Transcript: "Исходное"}
	bearer := loginAs(owner)
	recordDiaryFixture(t, store, owner, original)
	path := diaryClarificationPath(original.Date, original.ID, firstClarificationID)
	invalidPath := diaryClarificationPath("2024-02-30", "bad-id", "bad-key")
	put := func(token, path, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPut, path, "", body)
	}
	revoked := loginAs(owner)
	expectStatus(t, requestWithToken(handler, revoked, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	for _, token := range []string{"", revoked} {
		expectUnauthorized(t, put(token, invalidPath, "{"))
	}
	for _, args := range []struct{ date, entry, clarification, field string }{
		{"2024-02-30", original.ID, firstClarificationID, "date"},
		{original.Date, "bad-id", firstClarificationID, "entry_id"},
		{original.Date, original.ID, "bad-key", "clarification_id"},
	} {
		badPath := diaryClarificationPath(args.date, args.entry, args.clarification)
		expectDiaryClarificationError(t, put(bearer, badPath, clarificationBody(t, "Событие")), http.StatusBadRequest,
			apiError{Code: "invalid_request", Field: args.field})
	}
	for _, test := range []struct{ body, field string }{
		{`{}`, "body"},
		{`{"Event":"Текст"}`, "body"},
		{`{"event":"Текст","transcript":"Исходное уточнение"}`, "body"},
		{`{"event":"Текст","event":"Другое"}`, "body"},
		{`{"event":"Текст"} {}`, "body"},
		{`{"event":"` + "\xff" + `"}`, "body"},
		{`{"event":"Текст"}` + strings.Repeat(" ", diaryClarificationBodyLimitBytes), "body"},
		{`{"event":12}`, "event"},
		{`{"event":null}`, "event"},
		{`{"event":""}`, "event"},
		{`{"event":"\u2003\t\n"}`, "event"},
		{`{"event":"Те\u0000кст"}`, "event"},
		{`{"event":"\ud800"}`, "event"},
		{`{"event":"\udc00"}`, "event"},
		{`{"event":"\ud800\u0061"}`, "event"},
		{`{"event":"\ud800\\udc00"}`, "event"},
	} {
		expectDiaryClarificationError(t, put(bearer, path, test.body), http.StatusBadRequest,
			apiError{Code: "invalid_request", Field: test.field})
	}
	body := `{"event":"  \uD83D\uDE00 \ufffd \\ud800  "}`
	body += strings.Repeat(" ", diaryClarificationBodyLimitBytes-len(body))
	expectDiaryClarificationAccepted(t, put(bearer, path, body), http.StatusCreated)
	original.Events = []string{"  😀 \ufffd \\ud800  "}
	page := requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", "")
	expectDiaryDay(t, page, original.Date, []diary.Entry{original}, nil, new("😀 \ufffd \\ud800"))
}

func TestDiaryClarificationConcurrentRetryAndConflict(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	first := diary.Entry{ID: diaryTestID, Date: diaryTestDay}
	last := diary.Entry{ID: "d2345678-1234-4abc-8def-1234567890ab", Date: first.Date}
	recordDiaryFixture(t, store, owner, first)
	recordDiaryFixture(t, store, owner, last)
	runPair := func(clarificationID, entryID1, entryID2, event string, wantRetryOrConflict int) string {
		t.Helper()
		type result struct {
			entryID string
			writer  *httptest.ResponseRecorder
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		body := clarificationBody(t, event)
		for _, entryID := range []string{entryID1, entryID2} {
			go func() {
				<-start
				path := diaryClarificationPath(first.Date, entryID, clarificationID)
				w := requestWithToken(handler, bearer, http.MethodPut, path, "", body)
				results <- result{entryID, w}
			}()
		}
		close(start)
		winner, retry := <-results, <-results
		if retry.writer.Code == http.StatusCreated {
			winner, retry = retry, winner
		}
		expectDiaryClarificationAccepted(t, winner.writer, http.StatusCreated)
		if wantRetryOrConflict == http.StatusNoContent {
			expectDiaryClarificationAccepted(t, retry.writer, http.StatusNoContent)
		} else {
			expectDiaryClarificationError(t, retry.writer, http.StatusConflict, apiError{Code: "clarification_id_reused"})
		}
		return winner.entryID
	}
	runPair(firstClarificationID, first.ID, first.ID, "Одно событие", http.StatusNoContent)
	first.Events = []string{"Одно событие"}
	winner := runPair(secondClarificationID, first.ID, last.ID, "Общий ключ", http.StatusConflict)
	if winner == first.ID {
		first.Events = append(first.Events, "Общий ключ")
	} else {
		last.Events = []string{"Общий ключ"}
	}
	page := requestWithToken(handler, bearer, http.MethodGet, diaryTestPath, "", "")
	expectDiaryDay(t, page, first.Date, []diary.Entry{first, last}, nil, new("Общий ключ · Одно событие"))
}

func diaryClarificationPath(date, entryID, clarificationID string) string {
	return "/v1/diary/days/" + date + "/entries/" + entryID + "/clarifications/" + clarificationID
}

func clarificationBody(t *testing.T, event string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"event": event})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func expectDiaryClarificationAccepted(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	expectStatus(t, response, status)
	if response.Body.Len() != 0 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("clarification response must be empty and no-store")
	}
}

func expectDiaryClarificationError(t *testing.T, response *httptest.ResponseRecorder, status int, want apiError) {
	t.Helper()
	got := decode[map[string]string](t, response, status)
	expected := map[string]string{"code": want.Code}
	if want.Field != "" {
		expected["field"] = want.Field
	}
	if !reflect.DeepEqual(got, expected) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("clarification error = %v, want %v", got, expected)
	}
}
