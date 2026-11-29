package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/habits"
)

const simpleHabitBodyLimitBytes = 4 * 1024

type simpleHabitResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (a api) createSimpleHabit(w http.ResponseWriter, r *http.Request, account string) {
	habitID, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		invalid(w, "id")
		return
	}
	var input *struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &input, simpleHabitBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	habit, created, err := a.habitStore.CreateHabitWithID(r.Context(), account, habitID, input.Name)
	switch {
	case errors.Is(err, habits.ErrInvalidHabitID):
		invalid(w, "id")
		return
	case errors.Is(err, habits.ErrInvalidName):
		invalid(w, "name")
		return
	case errors.Is(err, habits.ErrHabitIDReused):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_id_reused"})
		return
	case err != nil:
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, simpleHabitResponse{ID: habit.ID, Name: habit.Name})
}
