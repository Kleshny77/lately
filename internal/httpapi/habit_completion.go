package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/habits"
)

const habitCompletionBodyLimitBytes = 1024

func (a api) recordHabitCompletion(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		writeError(w, habits.ErrNotFound)
		return
	}
	var input *struct {
		Date string `json:"date"`
	}
	if !readJSON(w, r, &input, habitCompletionBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	_, err := a.habitStore.RecordCompletion(r.Context(), account, id, input.Date, r.PathValue("completion_id"))
	switch {
	case errors.Is(err, habits.ErrInvalidDay):
		invalid(w, "date")
	case errors.Is(err, habits.ErrInvalidCompletionID):
		invalid(w, "completion_id")
	case errors.Is(err, habits.ErrCompletionConflict):
		writeJSON(w, http.StatusConflict, apiError{Code: "completion_id_reused"})
	case errors.Is(err, habits.ErrCompoundHabit):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_uses_parts"})
	case err != nil:
		writeError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a api) recordHabitPartCompletion(w http.ResponseWriter, r *http.Request, account string) {
	notFound := apiError{Code: "habit_part_not_found"}
	habitID, validHabit := normalizeUUID(r.PathValue("id"))
	partID, validPart := normalizeUUID(r.PathValue("part_id"))
	if !validHabit || !validPart {
		writeJSON(w, http.StatusNotFound, notFound)
		return
	}
	if !readEmptyBody(w, r) {
		return
	}
	_, err := a.habitStore.RecordPartCompletion(r.Context(), account, habitID, partID, r.PathValue("date"))
	switch {
	case errors.Is(err, habits.ErrInvalidDay):
		invalid(w, "date")
	case errors.Is(err, habits.ErrNotFound), errors.Is(err, habits.ErrNotCompoundHabit):
		writeJSON(w, http.StatusNotFound, notFound)
	case errors.Is(err, habits.ErrBeforeCompoundStart):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_not_started"})
	case err != nil:
		writeError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
