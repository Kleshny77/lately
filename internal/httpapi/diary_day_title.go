package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/diary"
)

const diaryDayTitleBodyLimitBytes = 4096

type diaryDayTitleResponse struct {
	Title string `json:"title"`
}

func (a api) saveDiaryDayTitle(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	title, ok := readDiarySingleTextField(w, r, "title", diaryDayTitleBodyLimitBytes)
	if !ok {
		return
	}
	state, err := a.diaryStore.SaveManualDayTitle(r.Context(), account, date, title)
	switch {
	case errors.Is(err, diary.ErrInvalidText):
		invalid(w, "title")
	case errors.Is(err, diary.ErrNotFound):
		writeJSON(w, http.StatusNotFound, apiError{Code: "diary_day_not_found"})
	case err != nil:
		writeError(w, err)
	default:
		writeJSON(w, http.StatusOK, diaryDayTitleResponse{Title: *state.Title})
	}
}
