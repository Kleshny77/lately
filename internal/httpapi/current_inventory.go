package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

func (a api) getCurrentInventory(w http.ResponseWriter, r *http.Request, account string) {
	name, unit, ok := readStockGroup(w, r)
	if !ok {
		return
	}
	current, err := a.store.CurrentInventory(r.Context(), account, name, unit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, current)
}

func (a api) adjustStockLot(w http.ResponseWriter, r *http.Request, account string) {
	lotID, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrStockLotNotFound)
		return
	}
	var input nutrition.AdjustStockLot
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	adjustment, created, err := a.store.AdjustStockLot(r.Context(), account, operation, lotID, input)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, adjustment)
}
