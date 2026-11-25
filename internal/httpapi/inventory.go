package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

func (a api) receiveStockLot(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.ReceiveStockLot
	if !readJSON(w, r, &input, 4096) {
		return
	}
	receiptID, valid := normalizeUUID(input.ReceiptID)
	if !valid {
		invalid(w, "receipt_id")
		return
	}
	input.ReceiptID = receiptID
	lot, created, err := a.store.ReceiveStockLot(r.Context(), account, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/inventory/lots/"+lot.ID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, lot)
}

func (a api) getStockLot(w http.ResponseWriter, r *http.Request, account string) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrStockLotNotFound)
		return
	}
	lot, err := a.store.StockLot(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lot)
}
