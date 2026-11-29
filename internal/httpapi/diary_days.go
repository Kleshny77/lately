package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/diary"
)

const defaultDiaryDaysLimit = 20

type diaryDaysResponse struct {
	Days       []diaryDayListItem `json:"days"`
	NextBefore *string            `json:"next_before"`
}

type diaryDayListItem struct {
	Date  string  `json:"date"`
	Title *string `json:"title,omitempty"`
}

func (a api) listDiaryDays(w http.ResponseWriter, r *http.Request, account string) {
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	var before *string
	if values, provided := query["before"]; provided {
		if len(values) != 1 {
			invalid(w, "before")
			return
		}
		before = &values[0]
	}
	limit := int64(defaultDiaryDaysLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > diary.MaxDayListLimit {
			invalid(w, "limit")
			return
		}
	}
	page, err := a.diaryStore.ListDays(r.Context(), account, before, int(limit))
	if errors.Is(err, diary.ErrInvalidDate) {
		invalid(w, "before")
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	days := make([]diaryDayListItem, len(page.Days))
	for i, day := range page.Days {
		days[i] = diaryDayListItem{Date: day.Date, Title: day.Title}
	}
	writeJSON(w, http.StatusOK, diaryDaysResponse{Days: days, NextBefore: page.NextBefore})
}
