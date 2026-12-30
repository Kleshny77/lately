package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

// Each position can contain three names even when JSON escapes non-ASCII text.
const maxReceiptJSONBytes = 640 * 1024

func (a api) createReceipt(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.CreateReceipt
	if !readUniqueJSON(w, r, &input, maxReceiptJSONBytes) {
		return
	}
	receipt, created, err := a.store.CreateReceipt(r.Context(), account, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/receipts/"+receipt.ID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, receipt)
}

func (a api) getReceipt(w http.ResponseWriter, r *http.Request, account string) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrReceiptNotFound)
		return
	}
	receipt, err := a.store.Receipt(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}
