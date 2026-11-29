package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"unicode/utf8"

	"lately/internal/diary"
)

const diaryClarificationBodyLimitBytes = 4096

func (a api) recordDiaryClarification(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	entryID, validEntry := normalizeUUID(r.PathValue("entry_id"))
	if !validEntry {
		invalid(w, "entry_id")
		return
	}
	clarificationID, validClarification := normalizeUUID(r.PathValue("clarification_id"))
	if !validClarification {
		invalid(w, "clarification_id")
		return
	}
	event, ok := readDiarySingleTextField(w, r, "event", diaryClarificationBodyLimitBytes)
	if !ok {
		return
	}

	created, err := a.diaryStore.RecordClarification(r.Context(), account, date, entryID, clarificationID, event)
	switch {
	case errors.Is(err, diary.ErrInvalidText):
		invalid(w, "event")
	case errors.Is(err, diary.ErrNotFound):
		writeJSON(w, http.StatusNotFound, apiError{Code: "diary_entry_not_found"})
	case errors.Is(err, diary.ErrClarificationIDReused):
		writeJSON(w, http.StatusConflict, apiError{Code: "clarification_id_reused"})
	case err != nil:
		writeError(w, err)
	case created:
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func readDiarySingleTextField(w http.ResponseWriter, r *http.Request, field string, limit int64) (string, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil || !utf8.Valid(body) {
		invalid(w, "body")
		return "", false
	}
	// Read the only allowed field directly to reject duplicates and case aliases.
	decoder := json.NewDecoder(bytes.NewReader(body))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return "", false
	}
	key, err := decoder.Token()
	if err != nil || key != field {
		invalid(w, "body")
		return "", false
	}
	var raw json.RawMessage
	var value string
	if decoder.Decode(&raw) != nil || json.Unmarshal(raw, &value) != nil || !validDiaryJSONSurrogates(raw) {
		invalid(w, field)
		return "", false
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return "", false
	}
	return value, true
}

// The JSON decoder validates escape syntax but replaces lone surrogates with U+FFFD.
// Scan the already validated string to distinguish those from a real U+FFFD.
func validDiaryJSONSurrogates(raw []byte) bool {
	for {
		slash := bytes.IndexByte(raw, '\\')
		if slash < 0 {
			return true
		}
		raw = raw[slash+1:]
		if raw[0] != 'u' {
			raw = raw[1:]
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[1:5]), 16, 16)
		raw = raw[5:]
		switch {
		case unit >= 0xDC00 && unit <= 0xDFFF:
			return false
		case unit >= 0xD800 && unit <= 0xDBFF:
			if len(raw) < 6 || raw[0] != '\\' || raw[1] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[2:6]), 16, 16)
			if low < 0xDC00 || low > 0xDFFF {
				return false
			}
			raw = raw[6:]
		}
	}
}
