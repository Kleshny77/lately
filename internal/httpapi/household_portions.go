package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"lately/internal/nutrition"
)

// The household evidence permits long escaped text and the optional estimate adds a source URL.
const householdMealBodyLimitBytes = 64 * 1024

type householdMealRequest struct {
	Name                 string                     `json:"name"`
	Date                 string                     `json:"date"`
	ProteinMgPer100g     *int                       `json:"protein_mg_per_100g"`
	CompositionVersionID *string                    `json:"composition_version_id"`
	ProductID            *string                    `json:"product_id"`
	ProteinEstimate      *nutrition.ProteinEstimate `json:"protein_estimate"`
	HouseholdPortion     json.RawMessage            `json:"household_portion"`
}

func (a api) createHouseholdMeal(w http.ResponseWriter, r *http.Request, account string) {
	operation, ok := readOperation(w, r)
	if !ok {
		return
	}
	var request *householdMealRequest
	if !readJSON(w, r, &request, householdMealBodyLimitBytes) {
		return
	}
	if request == nil {
		invalid(w, "body")
		return
	}
	var portion *nutrition.HouseholdPortionInput
	decoder := json.NewDecoder(bytes.NewReader(request.HouseholdPortion))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&portion); err != nil || portion == nil {
		invalid(w, "household_portion")
		return
	}
	meal, err := a.store.CreateHouseholdMeal(r.Context(), account, operation, nutrition.CreateHouseholdMeal{
		Name: request.Name, Date: request.Date, HouseholdPortion: portion,
		ProteinMgPer100g: request.ProteinMgPer100g, CompositionVersionID: request.CompositionVersionID,
		ProductID: request.ProductID, ProteinEstimate: request.ProteinEstimate,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/meals/"+meal.ID)
	writeJSON(w, http.StatusCreated, meal)
}
