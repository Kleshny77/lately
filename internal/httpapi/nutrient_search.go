package httpapi

import (
	"net/http"
	"time"

	"lately/internal/nutrition"
)

const nutrientSearchPath = "/v1/products/{id}/nutrient-search"

func (a api) getNutrientSearch(w http.ResponseWriter, r *http.Request, account string) {
	productID, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrNutrientSearchNotFound)
		return
	}
	job, err := a.store.NutrientSearch(r.Context(), account, productID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (a api) prioritizeNutrientSearch(w http.ResponseWriter, r *http.Request, account string) {
	productID, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrProductNotFound)
		return
	}
	if !readEmptyBody(w, r) {
		return
	}
	job, err := a.store.PrioritizeNutrientSearchWithSource(r.Context(), account, productID, a.nutrientSources...)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

type productCompositionResponse struct {
	ID         string                    `json:"id"`
	ProductID  string                    `json:"product_id"`
	SourceURL  string                    `json:"source_url"`
	RecordedAt time.Time                 `json:"recorded_at"`
	Nutrients  []productNutrientResponse `json:"nutrients"`
}

type productNutrientResponse struct {
	Code        string                 `json:"nutrient_code"`
	Unit        string                 `json:"unit"`
	BasisMilli  int64                  `json:"basis_milli"`
	BasisUnit   string                 `json:"basis_unit"`
	AmountMilli *int64                 `json:"amount_milli,omitempty"`
	RangeMilli  *nutrition.AmountRange `json:"range_milli,omitempty"`
}

func (a api) getProductComposition(w http.ResponseWriter, r *http.Request, account string) {
	productID, validProduct := normalizeUUID(r.PathValue("id"))
	versionID, validVersion := normalizeUUID(r.PathValue("version_id"))
	if !validProduct || !validVersion {
		writeError(w, nutrition.ErrProductCompositionNotFound)
		return
	}
	composition, err := a.store.ProductComposition(r.Context(), account, productID, versionID)
	if err != nil {
		writeError(w, err)
		return
	}
	response := productCompositionResponse{
		ID: composition.ID, ProductID: composition.ProductID, SourceURL: composition.SourceURL, RecordedAt: composition.RecordedAt,
		Nutrients: make([]productNutrientResponse, 0, len(composition.Nutrients)),
	}
	for _, nutrient := range composition.Nutrients {
		item := productNutrientResponse{
			Code: nutrient.NutrientCode, Unit: nutrient.Unit, BasisMilli: nutrient.BasisMilli,
			BasisUnit: nutrient.BasisUnit, AmountMilli: nutrient.AmountMilli,
		}
		if bounds := nutrient.Range; bounds != nil {
			item.RangeMilli = &nutrition.AmountRange{Min: bounds.MinMilli, Max: bounds.MaxMilli}
		}
		response.Nutrients = append(response.Nutrients, item)
	}
	writeJSON(w, http.StatusOK, response)
}
