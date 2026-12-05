package httpapi

import (
	"net/http"
	"time"

	"lately/internal/nutrition"
)

const (
	nutrientSearchPath             = "/v1/products/{id}/nutrient-search"
	productCompositionPath         = "/v1/products/{id}/composition-versions"
	maxProductCompositionJSONBytes = 64 * 1024
)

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
	SourceURL   string                 `json:"source_url,omitempty"`
}

type productCompositionRequest struct {
	SourceURL string                   `json:"source_url"`
	Nutrients []productNutrientRequest `json:"nutrients"`
}

type productNutrientRequest struct {
	Code        string `json:"nutrient_code"`
	Unit        string `json:"unit"`
	BasisMilli  int64  `json:"basis_milli"`
	BasisUnit   string `json:"basis_unit"`
	AmountMilli *int64 `json:"amount_milli"`
	RangeMilli  *struct {
		Min *int64 `json:"min"`
		Max *int64 `json:"max"`
	} `json:"range_milli"`
}

func (a api) confirmProductComposition(w http.ResponseWriter, r *http.Request, account string) {
	productID, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrProductNotFound)
		return
	}
	operation, valid := readOperation(w, r)
	var request *productCompositionRequest
	if !valid || !readJSON(w, r, &request, maxProductCompositionJSONBytes) {
		return
	}
	if request == nil {
		invalid(w, "body")
		return
	}
	input := nutrition.ProductCompositionInput{
		SourceURL: request.SourceURL,
		Nutrients: make([]nutrition.ProductNutrientInput, 0, len(request.Nutrients)),
	}
	for _, received := range request.Nutrients {
		entry := nutrition.ProductNutrientInput{
			NutrientCode: received.Code, AmountMilli: received.AmountMilli, Unit: received.Unit,
			BasisMilli: received.BasisMilli, BasisUnit: received.BasisUnit,
		}
		if bounds := received.RangeMilli; bounds != nil {
			if bounds.Min == nil || bounds.Max == nil {
				writeError(w, nutrition.ErrInvalidProductComposition)
				return
			}
			entry.Range = &nutrition.ProductNutrientRange{MinMilli: *bounds.Min, MaxMilli: *bounds.Max}
		}
		input.Nutrients = append(input.Nutrients, entry)
	}
	composition, err := a.store.ConfirmProductComposition(r.Context(), account, productID, operation, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/products/"+productID+"/composition-versions/"+composition.ID)
	writeJSON(w, http.StatusCreated, compositionResponse(composition))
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
	writeJSON(w, http.StatusOK, compositionResponse(composition))
}

func compositionResponse(composition nutrition.ProductComposition) productCompositionResponse {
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
		if nutrient.SourceURL != composition.SourceURL {
			item.SourceURL = nutrient.SourceURL
		}
		response.Nutrients = append(response.Nutrients, item)
	}
	return response
}
