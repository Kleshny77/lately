package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"lately/internal/nutrition"
)

const preparedBatchesPath = "/v1/prepared-batches"
const preparedBatchBodyLimitBytes = 32 * 1024

type preparedPortionSizeInput struct {
	Basis    json.RawMessage `json:"basis"`
	Fraction json.RawMessage `json:"fraction"`
	Grams    json.RawMessage `json:"grams"`
}

type preparedPortionSize struct {
	Basis    string
	Fraction nutrition.PreparedBatchFraction
	Grams    *int
}

func readPreparedPortionSize(w http.ResponseWriter, input preparedPortionSizeInput) (preparedPortionSize, bool) {
	var size preparedPortionSize
	if input.Grams != nil {
		if input.Basis != nil || input.Fraction != nil {
			invalid(w, "body")
			return size, false
		}
		if err := json.Unmarshal(input.Grams, &size.Grams); err != nil || size.Grams == nil {
			invalid(w, "grams")
			return size, false
		}
		return size, true
	}
	if input.Basis != nil {
		if err := json.Unmarshal(input.Basis, &size.Basis); err != nil {
			invalid(w, "body")
			return size, false
		}
	}
	if input.Fraction != nil {
		decoder := json.NewDecoder(bytes.NewReader(input.Fraction))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&size.Fraction); err != nil {
			invalid(w, "body")
			return size, false
		}
	}
	return size, true
}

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
	var input *struct {
		Date string `json:"date"`
		preparedPortionSizeInput
	}
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	size, ok := readPreparedPortionSize(w, input.preparedPortionSizeInput)
	if !ok {
		return
	}
	meal, err := a.store.CreatePreparedPortion(r.Context(), account, operation, r.PathValue("id"), nutrition.CreatePreparedPortion{
		Date: input.Date, Basis: size.Basis, Fraction: size.Fraction, Grams: size.Grams,
	})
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
	var input *struct {
		Revision int64 `json:"revision"`
		preparedPortionSizeInput
	}
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	if input == nil {
		invalid(w, "body")
		return
	}
	size, ok := readPreparedPortionSize(w, input.preparedPortionSizeInput)
	if !ok {
		return
	}
	meal, err := a.store.CorrectPreparedPortion(r.Context(), account, operation, id, nutrition.CorrectPreparedPortion{
		Revision: input.Revision, Basis: size.Basis, Fraction: size.Fraction, Grams: size.Grams,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}

func (a api) getPreparedPortionNutrients(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	portion, err := a.store.PreparedPortionNutrients(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, portion)
}
