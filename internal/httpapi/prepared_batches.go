package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

const preparedBatchesPath = "/v1/prepared-batches"
const preparedBatchBodyLimitBytes = 32 * 1024

func (a api) createPreparedBatch(w http.ResponseWriter, r *http.Request, account string) {
	operation, ok := readOperation(w, r)
	if !ok {
		return
	}
	var input *nutrition.CreatePreparedBatch
	if !readJSON(w, r, &input, preparedBatchBodyLimitBytes) {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	batch, err := a.store.CreatePreparedBatch(r.Context(), account, operation, *input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", preparedBatchesPath+"/"+batch.ID)
	writeJSON(w, http.StatusCreated, batch)
}

func (a api) getPreparedBatch(w http.ResponseWriter, r *http.Request, account string) {
	batch, err := a.store.PreparedBatch(r.Context(), account, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

func (a api) createPreparedPortion(w http.ResponseWriter, r *http.Request, account string) {
	var input *nutrition.CreatePreparedPortion
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	meal, err := a.store.CreatePreparedPortion(r.Context(), account, operation, r.PathValue("id"), *input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/meals/"+meal.ID)
	writeJSON(w, http.StatusCreated, meal)
}

func (a api) correctPreparedPortion(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	var input *nutrition.CorrectPreparedPortion
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	meal, err := a.store.CorrectPreparedPortion(r.Context(), account, operation, id, *input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}
