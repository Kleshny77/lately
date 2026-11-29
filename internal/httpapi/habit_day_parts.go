package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/habits"
)

type habitDayPartsResponse struct {
	Date           string         `json:"date"`
	CompletedCount int64          `json:"completed_count"`
	Goal           *int           `json:"goal"`
	Parts          []habitDayPart `json:"parts"`
}

type habitDayPart struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Completed bool   `json:"completed"`
}

func (a api) getHabitDayParts(w http.ResponseWriter, r *http.Request, account string) {
	habitID, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		writeError(w, habits.ErrNotFound)
		return
	}
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	dates := query["date"]
	if len(dates) != 1 {
		invalid(w, "date")
		return
	}
	day := dates[0]
	progress, err := a.habitStore.CompoundProgress(r.Context(), account, habitID, day)
	switch {
	case errors.Is(err, habits.ErrInvalidDay):
		invalid(w, "date")
		return
	case errors.Is(err, habits.ErrNotCompoundHabit):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_has_no_parts"})
		return
	case err != nil:
		writeError(w, err)
		return
	}
	parts := make([]habitDayPart, len(progress.Parts))
	for i, part := range progress.Parts {
		parts[i] = habitDayPart{ID: part.ID, Name: part.Name, Completed: part.Completed}
	}
	writeJSON(w, http.StatusOK, habitDayPartsResponse{
		Date: day, CompletedCount: progress.CompletedCount, Goal: progress.Goal, Parts: parts,
	})
}
