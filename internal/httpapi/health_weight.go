package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"lately/internal/healthweight"
)

const (
	WeightPath     = "/v1/health/weight"
	WeightSyncPath = "/v1/health/weight-sync"

	weightSyncBodyLimit  = 1024
	weightBatchBodyLimit = 32 * 1024
)

type weightAPI struct {
	store *healthweight.Store
}

func NewWeightHandler(store *healthweight.Store, sessions sessions) http.Handler {
	auth := api{sessions: sessions}
	handler := weightAPI{store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+WeightPath, auth.withSession(handler.read))
	mux.HandleFunc("PUT "+WeightPath, auth.withSession(handler.apply))
	mux.HandleFunc("PUT "+WeightSyncPath, auth.withSession(handler.setSync))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func (a weightAPI) read(w http.ResponseWriter, r *http.Request, account string) {
	if !readEmptyBody(w, r) {
		return
	}
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	for name := range query {
		switch name {
		case "from", "before", "limit":
		default:
			invalid(w, "query")
			return
		}
	}
	from, ok := weightQueryTime(query, "from")
	if !ok {
		invalid(w, "from")
		return
	}
	before, ok := weightQueryTime(query, "before")
	if !ok || (from != nil && before != nil && !from.Before(*before)) {
		invalid(w, "before")
		return
	}
	limit := int64(healthweight.MaxHistoryLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > healthweight.MaxHistoryLimit {
			invalid(w, "limit")
			return
		}
	}
	result, err := a.store.Read(r.Context(), account, from, before, int(limit))
	if err != nil {
		writeWeightError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func weightQueryTime(query url.Values, field string) (*time.Time, bool) {
	values, present := query[field]
	if !present {
		return nil, true
	}
	if len(values) != 1 {
		return nil, false
	}
	at, ok := weightTime(values[0])
	return &at, ok
}

func weightTime(raw string) (time.Time, bool) {
	if !consumedAtPattern.MatchString(raw) {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	return at, err == nil && at.Year() > 0 && !at.IsZero()
}

func (a weightAPI) setSync(w http.ResponseWriter, r *http.Request, account string) {
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	var enabled *bool
	var sourceID *string
	var revision *int64
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, weightSyncBodyLimit))
	if !decodeWeightFields(decoder, map[string]any{
		"enabled": &enabled, "source_id": &sourceID, "base_revision": &revision,
	}) {
		invalid(w, "body")
		return
	}
	if enabled == nil {
		invalid(w, "enabled")
		return
	}
	if revision == nil || *revision < 0 {
		invalid(w, "base_revision")
		return
	}
	if *enabled != (sourceID != nil) || (sourceID != nil && *sourceID == "") {
		invalid(w, "source_id")
		return
	}
	input := healthweight.SetSyncInput{Enabled: *enabled, BaseRevision: *revision}
	if sourceID != nil {
		input.SourceID = *sourceID
	}
	state, err := a.store.SetSync(r.Context(), account, input)
	if err != nil {
		writeWeightError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a weightAPI) apply(w http.ResponseWriter, r *http.Request, account string) {
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	var input healthweight.Batch
	var revision *int64
	var upserts []json.RawMessage
	var deletions []string
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, weightBatchBodyLimit))
	if !decodeWeightFields(decoder, map[string]any{
		"source_id": &input.SourceID, "base_revision": &revision, "upserts": &upserts, "deletes": &deletions,
	}) {
		invalid(w, "body")
		return
	}
	if revision == nil || *revision < 0 {
		invalid(w, "base_revision")
		return
	}
	if input.SourceID == "" {
		invalid(w, "source_id")
		return
	}
	if upserts == nil || deletions == nil || len(upserts)+len(deletions) > healthweight.MaxBatchChanges {
		invalid(w, "body")
		return
	}
	input.BaseRevision = *revision
	input.Upserts = make([]healthweight.Measurement, len(upserts))
	input.Deletes = deletions
	for i, raw := range upserts {
		measurement, ok := decodeWeightMeasurement(raw)
		if !ok {
			invalid(w, "upserts")
			return
		}
		input.Upserts[i] = measurement
	}
	state, err := a.store.Apply(r.Context(), account, input)
	if err != nil {
		writeWeightError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func decodeWeightMeasurement(raw json.RawMessage) (healthweight.Measurement, bool) {
	var measurement healthweight.Measurement
	var measuredAt string
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if !decodeWeightFields(decoder, map[string]any{
		"id": &measurement.ID, "measured_at": &measuredAt, "kilograms": &measurement.Kilograms,
	}) {
		return healthweight.Measurement{}, false
	}
	at, ok := weightTime(measuredAt)
	measurement.MeasuredAt = at
	return measurement, ok && measurement.ID != "" && measurement.Kilograms > 0
}

func decodeWeightFields(decoder *json.Decoder, fields map[string]any) bool {
	// The default struct decoder accepts duplicate or case-insensitive keys, which
	// can silently change the intended consent or revision.
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return false
	}
	for decoder.More() {
		name, err := decoder.Token()
		key, isString := name.(string)
		target, allowed := fields[key]
		if err != nil || !isString || !allowed {
			return false
		}
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, target) != nil {
			return false
		}
		delete(fields, key)
	}
	end, err := decoder.Token()
	return err == nil && end == json.Delim('}') && decoder.Decode(new(any)) == io.EOF
}

func writeWeightError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, healthweight.ErrInvalidInput):
		invalid(w, "body")
	case errors.Is(err, healthweight.ErrRevisionConflict):
		writeJSON(w, http.StatusConflict, apiError{Code: "weight_revision_conflict"})
	case errors.Is(err, healthweight.ErrSyncDisabled):
		writeJSON(w, http.StatusConflict, apiError{Code: "weight_sync_disabled"})
	case errors.Is(err, healthweight.ErrSourceConflict):
		writeJSON(w, http.StatusConflict, apiError{Code: "weight_source_conflict"})
	case errors.Is(err, healthweight.ErrDeletedMeasurement):
		writeJSON(w, http.StatusConflict, apiError{Code: "weight_measurement_deleted"})
	default:
		writeError(w, err)
	}
}
