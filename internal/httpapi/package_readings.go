package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

const (
	packageReadingsPath        = "/v1/products/{id}/package-readings"
	maxPackageReadingJSONBytes = 640 * 1024
)

func (a api) recordPackageReading(w http.ResponseWriter, r *http.Request, account string) {
	productID, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrProductNotFound)
		return
	}
	operation, ok := readOperation(w, r)
	var input nutrition.PackageReadingInput
	if !ok || !readJSON(w, r, &input, maxPackageReadingJSONBytes) {
		return
	}
	reading, err := a.store.RecordPackageReading(r.Context(), account, operation, productID, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/products/"+productID+"/package-readings/"+reading.ID)
	writeJSON(w, http.StatusCreated, reading)
}

func (a api) getPackageReading(w http.ResponseWriter, r *http.Request, account string) {
	productID, validProduct := normalizeUUID(r.PathValue("id"))
	readingID, validReading := normalizeUUID(r.PathValue("reading_id"))
	if !validProduct || !validReading {
		writeError(w, nutrition.ErrPackageReadingNotFound)
		return
	}
	reading, err := a.store.PackageReading(r.Context(), account, productID, readingID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, reading)
}
