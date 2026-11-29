package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/diary"
	"lately/internal/nutrition"
)

const diaryDaysPath = "/v1/diary/days"

func TestDiaryDaysListPagesAndAccountScope(t *testing.T) {
	store, pool, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	const other = "other-account"
	otherBearer := loginAs(other)
	const emptyAccount = "empty-account"
	if err := nutrition.NewStore(pool).EnsureAccount(t.Context(), emptyAccount); err != nil {
		t.Fatal(err)
	}
	newest := diary.Entry{
		ID: diaryTestID, Date: "2024-03-02",
		Transcript: "Исходная расшифровка", Events: []string{"Поездка в музей"},
	}
	sameDay := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: newest.Date, Transcript: "Вторая запись"}
	manual := diary.Entry{ID: "c2345678-1234-4abc-8def-1234567890ab", Date: diaryTestDay}
	legacy := diary.Entry{ID: "d2345678-1234-4abc-8def-1234567890ab", Date: "2024-02-27"}
	oldest := diary.Entry{ID: "e2345678-1234-4abc-8def-1234567890ab", Date: "2024-02-25", Transcript: "Только расшифровка"}
	for _, entry := range []diary.Entry{oldest, sameDay, manual, newest} {
		recordDiaryFixture(t, store, owner, entry)
	}
	// A date from before title generation may contain events without a title row.
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO diary_entries (account_id, id, entry_date, transcript, events)
		VALUES ($1, $2::text::uuid, $3::text::date, '', ARRAY['Старое событие'])`, owner, legacy.ID, legacy.Date); err != nil {
		t.Fatal(err)
	}
	const manualTitle = "  Моё название 📚\n "
	expectDiaryDayTitleResponse(t, putDiaryDayTitle(t, handler, bearer, manual.Date, manualTitle), manualTitle)
	foreignSameDate := diary.Entry{ID: newest.ID, Date: newest.Date, Events: []string{"День второго аккаунта"}}
	foreignOnly := diary.Entry{ID: manual.ID, Date: "2024-03-03", Events: []string{"День другого владельца"}}
	for _, entry := range []diary.Entry{foreignSameDate, foreignOnly} {
		recordDiaryFixture(t, store, other, entry)
	}

	get := func(token, query string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodGet, diaryDaysPath+query, "", "")
	}
	first := []diaryDayListItem{{Date: newest.Date, Title: new(newest.Events[0])}, {Date: manual.Date, Title: new(manualTitle)}}
	last := []diaryDayListItem{{Date: legacy.Date}, {Date: oldest.Date}}
	expectDiaryDays(t, get(bearer, "?limit=2&account_id="+other), first, new(manual.Date))
	expectDiaryDays(t, get(bearer, "?limit=2&before="+manual.Date), last, nil)
	expectDiaryDays(t, get(bearer, "?limit=2&before=2024-02-28"), last, nil)
	expectDiaryDays(t, get(bearer, "?before="+oldest.Date), nil, nil)
	expectDiaryDays(t, get(loginAs(emptyAccount), ""), nil, nil)
	expectDiaryDays(t, get(otherBearer, ""), []diaryDayListItem{
		{Date: foreignOnly.Date, Title: new(foreignOnly.Events[0])},
		{Date: foreignSameDate.Date, Title: new(foreignSameDate.Events[0])},
	}, nil)

	const event = "Прогулка у реки"
	path := diaryClarificationPath(legacy.Date, legacy.ID, firstClarificationID)
	w := requestWithToken(handler, bearer, http.MethodPut, path, "", clarificationBody(t, event))
	expectDiaryClarificationAccepted(t, w, http.StatusCreated)
	legacy.Events = []string{"Старое событие", event}
	const updatedTitle = "Прогулка у реки · Старое событие"
	expectDiaryDays(t, get(bearer, "?limit=2"), first, new(manual.Date))
	last[0].Title = new(updatedTitle)
	expectDiaryDays(t, get(bearer, "?limit=2&before="+manual.Date), last, nil)
	detail := requestWithToken(handler, bearer, http.MethodGet, diaryDaysPath+"/"+legacy.Date, "", "")
	expectDiaryDay(t, detail, legacy.Date, []diary.Entry{legacy}, nil, new(updatedTitle))
}

func TestDiaryDaysListDefaultLimitAndValidation(t *testing.T) {
	store, _, handler, loginAs := setupDiaryDayHTTP(t)
	bearer := loginAs(owner)
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	days := make([]diaryDayListItem, 0, 21)
	for i := 21; i > 0; i-- {
		date := base.AddDate(0, 0, i).Format(time.DateOnly)
		entry := diary.Entry{ID: fmt.Sprintf("%08x-1234-4abc-8def-1234567890ab", i), Date: date}
		recordDiaryFixture(t, store, owner, entry)
		days = append(days, diaryDayListItem{Date: date})
	}
	get := func(token, query string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodGet, diaryDaysPath+query, "", "")
	}
	expectDiaryDays(t, get(bearer, ""), days[:20], new(days[19].Date))
	expectDiaryDays(t, get(bearer, "?limit=100"), days, nil)

	for _, test := range []struct{ query, field string }{
		{"?before=", "before"},
		{"?before=0000-01-01", "before"},
		{"?before=2024-02-30", "before"},
		{"?before=2024-2-29", "before"},
		{"?before=2024-02-29&bef%6fre=2024-02-28", "before"},
		{"?limit=", "limit"},
		{"?limit=0", "limit"},
		{"?limit=01", "limit"},
		{"?limit=101", "limit"},
		{"?limit=1&l%69mit=1", "limit"},
		{"?before=%ZZ", "query"},
		{"?limit=1;before=2024-02-29", "query"},
	} {
		expectDiaryEntryInvalid(t, get(bearer, test.query), test.field)
	}
	expectUnauthorized(t, get("", "?before=%ZZ"))
	expectStatus(t, requestWithToken(handler, bearer, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, get(bearer, "?before=%ZZ"))
}

func expectDiaryDays(t *testing.T, response *httptest.ResponseRecorder, days []diaryDayListItem, next *string) {
	t.Helper()
	items := make([]any, len(days))
	for i, day := range days {
		item := map[string]any{"date": day.Date}
		if day.Title != nil {
			item["title"] = *day.Title
		}
		items[i] = item
	}
	want := map[string]any{"days": items, "next_before": nil}
	if next != nil {
		want["next_before"] = *next
	}
	got := decode[map[string]any](t, response, http.StatusOK)
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diary day list = %#v, want %#v", got, want)
	}
}
