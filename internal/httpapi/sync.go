package httpapi

import (
	"net/http"
	"net/url"
	"strconv"

	"lately/internal/nutrition"
)

const defaultChangesLimit = 100

func readQuery(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		invalid(w, "query")
		return nil, false
	}
	return query, true
}

func queryInteger(query url.Values, field string) (int64, bool) {
	values := query[field]
	if len(values) != 1 {
		return 0, false
	}
	value, err := strconv.ParseInt(values[0], 10, 64)
	return value, err == nil && value >= 0 && strconv.FormatInt(value, 10) == values[0]
}

func (a api) syncSnapshot(w http.ResponseWriter, r *http.Request, account string) {
	snapshot, err := a.store.Snapshot(r.Context(), account)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (a api) syncChanges(w http.ResponseWriter, r *http.Request, account string) {
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	after, ok := queryInteger(query, "after")
	if !ok {
		invalid(w, "after")
		return
	}
	limit := int64(defaultChangesLimit)
	if query.Has("limit") {
		limit, ok = queryInteger(query, "limit")
		if !ok || limit < 1 || limit > nutrition.MaxSyncPageSize {
			invalid(w, "limit")
			return
		}
	}
	if a.syncRequireSnapshot {
		writeError(w, nutrition.ErrSnapshotRequired)
		return
	}
	page, err := a.store.Changes(r.Context(), account, after, int(limit))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}
