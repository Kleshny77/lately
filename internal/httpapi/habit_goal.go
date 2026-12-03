package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"lately/internal/habits"
)

const (
	habitGoalBodyLimitBytes = 1024
	// A goal sent as a JSON number must round-trip through number-based clients.
	maxHabitTimesPerDay = 1<<53 - 1
)

func (a api) setHabitGoal(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		writeError(w, habits.ErrNotFound)
		return
	}
	var input *struct {
		TimesPerDay json.RawMessage `json:"times_per_day"`
	}
	if !readJSON(w, r, &input, habitGoalBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	var timesPerDay *int
	if err := json.Unmarshal(input.TimesPerDay, &timesPerDay); err != nil ||
		(timesPerDay != nil && int64(*timesPerDay) > maxHabitTimesPerDay) {
		invalid(w, "times_per_day")
		return
	}

	err := a.habitStore.SetGoal(r.Context(), account, id, r.PathValue("date"), timesPerDay)
	switch {
	case errors.Is(err, habits.ErrInvalidDay):
		invalid(w, "date")
	case errors.Is(err, habits.ErrInvalidGoal):
		invalid(w, "times_per_day")
	case errors.Is(err, habits.ErrRetroactiveGoal):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_goal_date_conflict"})
	case errors.Is(err, habits.ErrCompoundHabit):
		writeJSON(w, http.StatusConflict, apiError{Code: "habit_uses_parts"})
	case err != nil:
		writeError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
