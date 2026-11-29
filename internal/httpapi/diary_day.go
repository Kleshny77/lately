package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/diary"
)

const defaultDiaryDayLimit = 20

type diaryDayResponse struct {
	Date      string          `json:"date"`
	Title     *string         `json:"title,omitempty"`
	Entries   []diaryDayEntry `json:"entries"`
	NextAfter *string         `json:"next_after"`
}

type diaryDayEntry struct {
	ID         string   `json:"id"`
	Transcript string   `json:"transcript"`
	Events     []string `json:"events"`
}

func (a api) getDiaryDay(w http.ResponseWriter, r *http.Request, account string) {
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	var after *string
	if values, provided := query["after"]; provided {
		if len(values) != 1 {
			invalid(w, "after")
			return
		}
		after = &values[0]
	}
	limit := int64(defaultDiaryDayLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > diary.MaxDayEntriesLimit {
			invalid(w, "limit")
			return
		}
	}
	date := r.PathValue("date")
	page, title, err := a.diaryStore.DayEntriesWithTitle(r.Context(), account, date, after, int(limit))
	switch {
	case errors.Is(err, diary.ErrInvalidDate):
		invalid(w, "date")
		return
	case errors.Is(err, diary.ErrInvalidID):
		invalid(w, "after")
		return
	case err != nil:
		writeError(w, err)
		return
	}
	entries := make([]diaryDayEntry, len(page.Entries))
	for i, entry := range page.Entries {
		entries[i] = diaryDayEntry{ID: entry.ID, Transcript: entry.Transcript, Events: entry.Events}
	}
	writeJSON(w, http.StatusOK, diaryDayResponse{Date: date, Title: title, Entries: entries, NextAfter: page.NextAfter})
}
