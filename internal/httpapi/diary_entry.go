package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"lately/internal/diary"
)

const diaryEntryBodyLimitBytes = 32 * 1024

func (a api) recordDiaryEntry(w http.ResponseWriter, r *http.Request, account string) {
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
	entry, ok := readDiaryEntry(w, r)
	if !ok {
		return
	}
	entry.ID, entry.Date = id, date
	saved, created, err := a.diaryStore.RecordEntry(r.Context(), account, entry)
	if errors.Is(err, diary.ErrEntryIDReused) {
		writeJSON(w, http.StatusConflict, apiError{Code: "diary_entry_id_reused"})
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, diaryDayEntry{ID: saved.ID, Transcript: saved.Transcript, Events: saved.Events})
}

func readDiaryEntry(w http.ResponseWriter, r *http.Request) (diary.Entry, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, diaryEntryBodyLimitBytes))
	if err != nil || !utf8.Valid(body) {
		invalid(w, "body")
		return diary.Entry{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return diary.Entry{}, false
	}
	var transcript, events json.RawMessage
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			invalid(w, "body")
			return diary.Entry{}, false
		}
		var field *json.RawMessage
		switch key {
		case "transcript":
			field = &transcript
		case "events":
			field = &events
		default:
			invalid(w, "body")
			return diary.Entry{}, false
		}
		if *field != nil || decoder.Decode(field) != nil {
			invalid(w, "body")
			return diary.Entry{}, false
		}
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return diary.Entry{}, false
	}

	text, ok := decodeDiaryText(transcript)
	if !ok {
		invalid(w, "transcript")
		return diary.Entry{}, false
	}
	var items []json.RawMessage
	if json.Unmarshal(events, &items) != nil || items == nil {
		invalid(w, "events")
		return diary.Entry{}, false
	}
	entry := diary.Entry{Transcript: text, Events: make([]string, len(items))}
	for i, item := range items {
		text, ok := decodeDiaryText(item)
		if !ok {
			invalid(w, "events")
			return diary.Entry{}, false
		}
		entry.Events[i] = text
	}
	return entry, true
}

func decodeDiaryText(raw json.RawMessage) (string, bool) {
	var text string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil || !validDiaryJSONSurrogates(raw) ||
		strings.IndexByte(text, 0) >= 0 {
		return "", false
	}
	return text, true
}
