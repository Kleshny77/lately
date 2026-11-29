package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/habits"
)

const compoundHabitBodyLimitBytes = 32 * 1024

type compoundHabitResponse struct {
	ID        string              `json:"id"`
	Name      string              `json:"name"`
	StartDate string              `json:"start_date"`
	Parts     []compoundHabitPart `json:"parts"`
}

type compoundHabitPart struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (a api) createCompoundHabit(w http.ResponseWriter, r *http.Request, account string) {
	habitID, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		invalid(w, "id")
		return
	}
	var input *struct {
		Name      string   `json:"name"`
		StartDate string   `json:"start_date"`
		Parts     []string `json:"parts"`
	}
	if !readJSON(w, r, &input, compoundHabitBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	habit, created, err := a.habitStore.CreateCompoundHabitWithID(r.Context(), account, habitID, input.Name, input.StartDate, input.Parts)
	switch {
	case errors.Is(err, habits.ErrInvalidHabitID):
		invalid(w, "id")
		return
	case errors.Is(err, habits.ErrInvalidName):
		invalid(w, "name")
		return
	case errors.Is(err, habits.ErrInvalidDay):
		invalid(w, "start_date")
		return
	case errors.Is(err, habits.ErrInvalidParts):
		invalid(w, "parts")
		return
	case errors.Is(err, habits.ErrHabitIDReused):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_id_reused"})
		return
	case err != nil:
		writeError(w, err)
		return
	}
	parts := make([]compoundHabitPart, len(habit.Parts))
	for i, part := range habit.Parts {
		parts[i] = compoundHabitPart{ID: part.ID, Name: part.Name}
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, compoundHabitResponse{
		ID: habit.ID, Name: habit.Name, StartDate: habit.StartDay, Parts: parts,
	})
}
