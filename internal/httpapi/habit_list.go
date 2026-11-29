package httpapi

import (
	"errors"
	"net/http"

	"lately/internal/habits"
)

const defaultHabitListLimit = 50

type habitListResponse struct {
	Habits    []habitListEntry `json:"habits"`
	NextAfter *string          `json:"next_after"`
}

type habitListEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

func (a api) listHabits(w http.ResponseWriter, r *http.Request, account string) {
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
	limit := int64(defaultHabitListLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > habits.MaxHabitListLimit {
			invalid(w, "limit")
			return
		}
	}
	page, err := a.habitStore.ListHabits(r.Context(), account, after, int(limit))
	if errors.Is(err, habits.ErrInvalidHabitID) {
		invalid(w, "after")
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	entries := make([]habitListEntry, len(page.Habits))
	for i, habit := range page.Habits {
		entries[i] = habitListEntry{ID: habit.ID, Name: habit.Name, Kind: habit.Kind}
	}
	writeJSON(w, http.StatusOK, habitListResponse{Habits: entries, NextAfter: page.NextAfter})
}
