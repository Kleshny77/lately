package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"lately/internal/wellbeing"
)

const (
	defaultWellbeingDayLimit     = 20
	wellbeingEntryBodyLimitBytes = 4096
)

type wellbeingEntryResponse struct {
	ID     string `json:"id"`
	Mood   *int   `json:"mood"`
	Energy *int   `json:"energy"`
}

type wellbeingDayResponse struct {
	Date      string                   `json:"date"`
	Entries   []wellbeingEntryResponse `json:"entries"`
	NextAfter *string                  `json:"next_after"`
}

func (a api) recordWellbeingEntry(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	id, ok := normalizeUUID(r.PathValue("entry_id"))
	if !ok {
		invalid(w, "entry_id")
		return
	}
	entry, ok := readWellbeingEntry(w, r)
	if !ok {
		return
	}
	entry.Date, entry.ID = date, id
	saved, created, err := a.wellbeingStore.RecordEntry(r.Context(), account, entry)
	if err != nil {
		writeWellbeingError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, wellbeingEntryResponse{ID: saved.ID, Mood: saved.Mood, Energy: saved.Energy})
}

func readWellbeingEntry(w http.ResponseWriter, r *http.Request) (wellbeing.Entry, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, wellbeingEntryBodyLimitBytes))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return wellbeing.Entry{}, false
	}
	var mood, energy json.RawMessage
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			invalid(w, "body")
			return wellbeing.Entry{}, false
		}
		var field *json.RawMessage
		switch key {
		case "mood":
			field = &mood
		case "energy":
			field = &energy
		default:
			invalid(w, "body")
			return wellbeing.Entry{}, false
		}
		if *field != nil || decoder.Decode(field) != nil {
			invalid(w, "body")
			return wellbeing.Entry{}, false
		}
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return wellbeing.Entry{}, false
	}
	var entry wellbeing.Entry
	if mood != nil && json.Unmarshal(mood, &entry.Mood) != nil {
		invalid(w, "mood")
		return wellbeing.Entry{}, false
	}
	if energy != nil && json.Unmarshal(energy, &entry.Energy) != nil {
		invalid(w, "energy")
		return wellbeing.Entry{}, false
	}
	return entry, true
}

func (a api) getWellbeingDay(w http.ResponseWriter, r *http.Request, account string) {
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
	limit := int64(defaultWellbeingDayLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > wellbeing.MaxDayEntriesLimit {
			invalid(w, "limit")
			return
		}
	}
	date := r.PathValue("date")
	page, err := a.wellbeingStore.DayEntries(r.Context(), account, date, after, int(limit))
	if err != nil {
		writeWellbeingError(w, err)
		return
	}
	entries := make([]wellbeingEntryResponse, len(page.Entries))
	for i, entry := range page.Entries {
		entries[i] = wellbeingEntryResponse{ID: entry.ID, Mood: entry.Mood, Energy: entry.Energy}
	}
	writeJSON(w, http.StatusOK, wellbeingDayResponse{Date: date, Entries: entries, NextAfter: page.NextAfter})
}

func writeWellbeingError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, wellbeing.ErrEntryIDReused):
		writeJSON(w, http.StatusConflict, apiError{Code: "wellbeing_entry_id_reused"})
	case errors.Is(err, wellbeing.ErrInvalidDate):
		invalid(w, "date")
	case errors.Is(err, wellbeing.ErrInvalidCursor):
		invalid(w, "after")
	case errors.Is(err, wellbeing.ErrInvalidLimit):
		invalid(w, "limit")
	case errors.Is(err, wellbeing.ErrInvalidID):
		invalid(w, "entry_id")
	case errors.Is(err, wellbeing.ErrInvalidMood):
		invalid(w, "mood")
	case errors.Is(err, wellbeing.ErrInvalidEnergy):
		invalid(w, "energy")
	case errors.Is(err, wellbeing.ErrMissingRating):
		invalid(w, "body")
	default:
		writeError(w, err)
	}
}
