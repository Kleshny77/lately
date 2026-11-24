package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"daily-life/internal/nutrition"
)

type api struct {
	store   *nutrition.Store
	account string
}

var (
	operationPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	mealIDPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// NewDevHandler grants one local development credential access to one account.
func NewDevHandler(store *nutrition.Store, account, token string) http.Handler {
	api := api{store: store, account: account}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/meals", api.createMeal)
	mux.HandleFunc("GET /v1/meals/{id}", api.getMeal)
	mux.HandleFunc("PATCH /v1/meals/{id}/portion", api.correctPortion)
	mux.HandleFunc("GET /v1/meals/{id}/revisions", api.getHistory)
	mux.HandleFunc("GET /v1/nutrition/days/{date}", api.getSummary)
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		digest := sha256.Sum256([]byte(provided))
		if !ok || token == "" || subtle.ConstantTimeCompare(digest[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, apiError{Code: "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type apiError struct {
	Code    string          `json:"code"`
	Field   string          `json:"field,omitempty"`
	Current *nutrition.Meal `json:"current,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, err error) {
	var conflict nutrition.VersionConflict
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, apiError{Code: "revision_conflict", Current: &conflict.Current})
	case errors.Is(err, nutrition.ErrOperationReuse):
		writeJSON(w, http.StatusConflict, apiError{Code: "operation_id_reused"})
	case errors.Is(err, nutrition.ErrNotFound):
		writeJSON(w, http.StatusNotFound, apiError{Code: "meal_not_found"})
	default:
		writeJSON(w, http.StatusInternalServerError, apiError{Code: "storage_error"})
	}
}

func invalid(w http.ResponseWriter, field string) {
	writeJSON(w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: field})
}

func readCommand(w http.ResponseWriter, r *http.Request, input any) (string, bool) {
	operation := r.Header.Get("Idempotency-Key")
	if !operationPattern.MatchString(operation) {
		invalid(w, "Idempotency-Key")
		return "", false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return "", false
	}
	return operation, true
}

func validDate(raw string) bool {
	date, err := time.Parse(time.DateOnly, raw)
	return err == nil && date.Year() > 0 && date.Format(time.DateOnly) == raw
}

func validGrams(grams int) bool { return grams > 0 && grams <= 100000 }

func (a api) createMeal(w http.ResponseWriter, r *http.Request) {
	var input nutrition.CreateMeal
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	switch {
	case input.Name == "" || utf8.RuneCountInString(input.Name) > 160 || strings.ContainsRune(input.Name, 0):
		invalid(w, "name")
		return
	case !validDate(input.Date):
		invalid(w, "date")
		return
	case !validGrams(input.Grams):
		invalid(w, "grams")
		return
	case input.ProteinMgPer100g != nil && (*input.ProteinMgPer100g < 0 || *input.ProteinMgPer100g > 100000):
		invalid(w, "protein_mg_per_100g")
		return
	}
	meal, err := a.store.Create(r.Context(), a.account, operation, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/meals/"+meal.ID)
	writeJSON(w, http.StatusCreated, meal)
}

func (a api) correctPortion(w http.ResponseWriter, r *http.Request) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	var input nutrition.CorrectPortion
	operation, ok := readCommand(w, r, &input)
	if !ok {
		return
	}
	if !validGrams(input.Grams) {
		invalid(w, "grams")
		return
	}
	if input.Revision < 1 {
		invalid(w, "revision")
		return
	}
	meal, err := a.store.Correct(r.Context(), a.account, operation, id, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}

func readMealID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := strings.ToLower(r.PathValue("id"))
	if !mealIDPattern.MatchString(id) {
		writeError(w, nutrition.ErrNotFound)
		return "", false
	}
	return id, true
}

func (a api) getMeal(w http.ResponseWriter, r *http.Request) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	meal, err := a.store.Meal(r.Context(), a.account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}

func (a api) getHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	history, err := a.store.History(r.Context(), a.account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, history)
}

func (a api) getSummary(w http.ResponseWriter, r *http.Request) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	summary, err := a.store.Summary(r.Context(), a.account, date)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
