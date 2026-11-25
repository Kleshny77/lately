package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

const stockCountsPath = "/v1/inventory/counts"

func (a api) createStockCount(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.CreateStockCount
	if !readJSON(w, r, &input, 4096) {
		return
	}
	count, created, err := a.store.CreateStockCount(r.Context(), account, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", stockCountsPath+"/"+count.ID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, count)
}

func (a api) getLatestStockCount(w http.ResponseWriter, r *http.Request, account string) {
	name, unit, ok := readStockGroup(w, r)
	if !ok {
		return
	}
	count, err := a.store.LatestStockCount(r.Context(), account, name, unit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, count)
}

func readStockGroup(w http.ResponseWriter, r *http.Request) (name, unit string, ok bool) {
	query, ok := readQuery(w, r)
	if !ok {
		return "", "", false
	}
	names := query["name"]
	if len(names) != 1 {
		invalid(w, "name")
		return "", "", false
	}
	units := query["quantity_unit"]
	if len(units) != 1 {
		invalid(w, "quantity_unit")
		return "", "", false
	}
	return names[0], units[0], true
}

func (a api) getStockCount(w http.ResponseWriter, r *http.Request, account string) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrStockCountNotFound)
		return
	}
	count, err := a.store.StockCount(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, count)
}
