package httpapi

import (
	"net/http"

	"lately/internal/nutrition"
)

const maxProductJSONBytes = 8 * 1024

func (a api) createProduct(w http.ResponseWriter, r *http.Request, account string) {
	var input nutrition.CreateProduct
	if !readJSON(w, r, &input, maxProductJSONBytes) {
		return
	}
	product, err := a.store.CreateProductCard(r.Context(), account, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/products/"+product.ID)
	writeJSON(w, http.StatusCreated, product)
}

func (a api) getProduct(w http.ResponseWriter, r *http.Request, account string) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrProductNotFound)
		return
	}
	product, err := a.store.Product(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, product)
}

func (a api) resolvePurchasedProduct(w http.ResponseWriter, r *http.Request, account string) {
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	values := query["q"]
	if len(values) != 1 {
		invalid(w, "q")
		return
	}
	result, err := a.store.ResolvePurchasedProduct(r.Context(), account, values[0])
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
