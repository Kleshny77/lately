package httpapi

import (
	"net/http"
	"net/url"

	"lately/internal/nutrition"
)

func (a api) findPreparedBatchSources(w http.ResponseWriter, r *http.Request, account string) {
	if !readEmptyBody(w, r) {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	names := query["name"]
	if err != nil || len(query) != 1 || len(names) != 1 {
		invalid(w, "query")
		return
	}
	sources, err := a.store.FindPreparedBatchSources(r.Context(), account, names[0])
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sources)
}

func (a api) previewPreparedBatchRepeat(w http.ResponseWriter, r *http.Request, account string) {
	if !readEmptyBody(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	preview, err := a.store.PreviewPreparedBatchRepeat(r.Context(), account, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (a api) repeatPreparedBatch(w http.ResponseWriter, r *http.Request, account string) {
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	operation, ok := readOperation(w, r)
	if !ok {
		return
	}
	var input *nutrition.RepeatPreparedBatch
	if !readJSON(w, r, &input, preparedBatchBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	batch, err := a.store.RepeatPreparedBatch(r.Context(), account, operation, r.PathValue("id"), *input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", preparedBatchesPath+"/"+batch.ID)
	writeJSON(w, http.StatusCreated, batch)
}
