package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

func (a api) receiveStockLot(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.ReceiveStockLot
	if !readUniqueJSON(w, r, &input, 4096) {
		return
	}
	receiptID, valid := normalizeUUID(input.ReceiptID)
	if !valid {
		invalid(w, "receipt_id")
		return
	}
	input.ReceiptID = receiptID
	lot, created, err := a.store.ReceiveStockLot(r.Context(), account, input)
	writeStockLotResult(w, lot, created, err)
}

func (a api) receiveManualStockLot(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.CreateManualStockLot
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	lot, created, err := a.store.ReceiveManualStockLot(r.Context(), account, operation, input)
	writeStockLotResult(w, lot, created, err)
}

func writeStockLotResult(w http.ResponseWriter, lot nutrition.StockLot, created bool, err error) {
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

func (a api) getMealStockDebit(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	state, err := a.store.MealStockDebit(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a api) completeMealStockDebit(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	var debit nutrition.StockDebit
	if !readJSON(w, r, &debit, 4096) {
		return
	}
	lotID, valid := normalizeUUID(debit.LotID)
	if !valid {
		invalid(w, "lot_id")
		return
	}
	debit.LotID = lotID
	state, err := a.store.CompleteStockDebit(r.Context(), account, id, debit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}
