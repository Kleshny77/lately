package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"lately/internal/accounts"
	"lately/internal/diary"
	"lately/internal/habits"
	"lately/internal/nutrition"
	"lately/internal/wellbeing"
)

type sessions interface {
	Challenge(context.Context) (accounts.LoginChallenge, error)
	Login(context.Context, string) (accounts.IssuedSession, error)
	Authenticate(context.Context, string) (string, error)
	Revoke(context.Context, string) error
}

type api struct {
	store               *nutrition.Store
	habitStore          *habits.Store
	diaryStore          *diary.Store
	wellbeingStore      *wellbeing.Store
	sessions            sessions
	nutrientSources     []nutrition.ExternalNutrientSource
	syncRequireSnapshot bool
}

// The meal name and estimate URL may both use JSON escape sequences.
const mealBodyLimitBytes = 32 * 1024

var (
	operationPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	consumedAtPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)
)

func NewHandler(store *nutrition.Store, sessions sessions) http.Handler {
	return NewHandlerWithNutrientSource(store, sessions)
}

func NewHandlerWithNutrientSource(store *nutrition.Store, sessions sessions, nutrientSources ...nutrition.ExternalNutrientSource) http.Handler {
	return NewHandlerWithHabits(store, sessions, nil, nutrientSources...)
}

func NewHandlerWithHabits(store *nutrition.Store, sessions sessions, habitStore *habits.Store, nutrientSources ...nutrition.ExternalNutrientSource) http.Handler {
	return NewHandlerWithDiary(store, sessions, habitStore, nil, nutrientSources...)
}

func NewHandlerWithDiary(store *nutrition.Store, sessions sessions, habitStore *habits.Store, diaryStore *diary.Store, nutrientSources ...nutrition.ExternalNutrientSource) http.Handler {
	return NewHandlerWithWellbeing(store, sessions, habitStore, diaryStore, nil, nutrientSources...)
}

func NewHandlerWithWellbeing(store *nutrition.Store, sessions sessions, habitStore *habits.Store, diaryStore *diary.Store, wellbeingStore *wellbeing.Store, nutrientSources ...nutrition.ExternalNutrientSource) http.Handler {
	return NewHandlerWithOptions(store, sessions, habitStore, diaryStore, wellbeingStore, HandlerOptions{}, nutrientSources...)
}

// HandlerOptions describes server-side behavior that defaults to the regular API.
type HandlerOptions struct {
	SyncRequireSnapshot bool
}

func NewHandlerWithOptions(store *nutrition.Store, sessions sessions, habitStore *habits.Store, diaryStore *diary.Store, wellbeingStore *wellbeing.Store, options HandlerOptions, nutrientSources ...nutrition.ExternalNutrientSource) http.Handler {
	api := api{
		store: store, habitStore: habitStore, diaryStore: diaryStore, wellbeingStore: wellbeingStore,
		sessions: sessions, nutrientSources: nutrientSources, syncRequireSnapshot: options.SyncRequireSnapshot,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/challenges", api.challenge)
	mux.HandleFunc("POST /v1/auth/sessions", api.login)
	mux.HandleFunc("DELETE /v1/auth/session", api.logout)
	mux.HandleFunc("POST /v1/meals", api.withSession(api.createMeal))
	mux.HandleFunc("POST /v1/meals/household", api.withSession(api.createHouseholdMeal))
	mux.HandleFunc("GET /v1/meals/export.csv", api.withSession(api.exportMeals))
	mux.HandleFunc("GET /v1/meals/{id}", api.withSession(api.getMeal))
	mux.HandleFunc("DELETE /v1/meals/{id}", api.withSession(api.deleteMeal))
	mux.HandleFunc("PATCH /v1/meals/{id}/portion", api.withSession(api.correctPortion))
	mux.HandleFunc("PATCH /v1/meals/{id}/time", api.withSession(api.correctMealTime))
	mux.HandleFunc("PATCH /v1/meals/{id}/prepared-portion", api.withSession(api.correctPreparedPortion))
	mux.HandleFunc("GET /v1/meals/{id}/prepared-nutrients", api.withSession(api.getPreparedPortionNutrients))
	mux.HandleFunc("GET /v1/meals/{id}/revisions", api.withSession(api.getHistory))
	mux.HandleFunc("GET /v1/meals/{id}/stock-debit", api.withSession(api.getMealStockDebit))
	mux.HandleFunc("PUT /v1/meals/{id}/stock-debit", api.withSession(api.completeMealStockDebit))
	mux.HandleFunc("POST /v1/products", api.withSession(api.createProduct))
	mux.HandleFunc("GET /v1/products/from-purchases", api.withSession(api.resolvePurchasedProduct))
	mux.HandleFunc("GET /v1/products/{id}", api.withSession(api.getProduct))
	mux.HandleFunc("GET "+nutrientSearchPath, api.withSession(api.getNutrientSearch))
	mux.HandleFunc("POST "+nutrientSearchPath, api.withSession(api.prioritizeNutrientSearch))
	mux.HandleFunc("POST "+productCompositionPath, api.withSession(api.confirmProductComposition))
	mux.HandleFunc("GET "+productCompositionPath+"/{version_id}", api.withSession(api.getProductComposition))
	mux.HandleFunc("POST "+packageReadingsPath, api.withSession(api.recordPackageReading))
	mux.HandleFunc("GET "+packageReadingsPath+"/{reading_id}", api.withSession(api.getPackageReading))
	mux.HandleFunc("POST /v1/receipts", api.withSession(api.createReceipt))
	mux.HandleFunc("GET /v1/receipts/{id}", api.withSession(api.getReceipt))
	mux.HandleFunc("POST /v1/inventory/lots", api.withSession(api.receiveStockLot))
	mux.HandleFunc("POST /v1/inventory/lots/manual", api.withSession(api.receiveManualStockLot))
	mux.HandleFunc("GET /v1/inventory/lots/{id}", api.withSession(api.getStockLot))
	mux.HandleFunc("PUT /v1/inventory/lots/{id}/expiry", api.withSession(api.setStockLotExpiry))
	mux.HandleFunc("POST /v1/inventory/lots/{id}/adjustments", api.withSession(api.adjustStockLot))
	mux.HandleFunc("GET /v1/inventory/current", api.withSession(api.getCurrentInventory))
	mux.HandleFunc("POST "+stockCountsPath, api.withSession(api.createStockCount))
	mux.HandleFunc("GET "+stockCountsPath, api.withSession(api.getLatestStockCount))
	mux.HandleFunc("GET "+stockCountsPath+"/{id}", api.withSession(api.getStockCount))
	mux.HandleFunc("POST "+preparedBatchesPath, api.withSession(api.createPreparedBatch))
	mux.HandleFunc("GET "+preparedBatchesPath, api.withSession(api.findPreparedBatchSources))
	mux.HandleFunc("GET "+preparedBatchesPath+"/{id}", api.withSession(api.getPreparedBatch))
	mux.HandleFunc("GET "+preparedBatchesPath+"/{id}/repeat-preview", api.withSession(api.previewPreparedBatchRepeat))
	mux.HandleFunc("POST "+preparedBatchesPath+"/{id}/repeat", api.withSession(api.repeatPreparedBatch))
	mux.HandleFunc("POST "+preparedBatchesPath+"/{id}/portions", api.withSession(api.createPreparedPortion))
	mux.HandleFunc("GET /v1/nutrition/days/{date}", api.withSession(api.getSummary))
	mux.HandleFunc("GET /v1/nutrition/days/{date}/meals", api.withSession(api.getDayMeals))
	mux.HandleFunc("GET "+wakeFoodDayOverviewPath, api.withSession(api.getWakeFoodDayOverview))
	mux.HandleFunc("GET "+foodDayPreferencesPath, api.withSession(api.getFoodDayPreferences))
	mux.HandleFunc("PUT "+foodDayPreferencesPath, api.withSession(api.setFoodDayPreferences))
	mux.HandleFunc("GET /v1/nutrition/weeks/{date}", api.withSession(api.getWeekSummary))
	mux.HandleFunc("GET "+foodDayNightPath, api.withSession(api.getFoodDayNight))
	mux.HandleFunc("PUT "+foodDayNightPath, api.withSession(api.setFoodDayNight))
	mux.HandleFunc("GET /v1/nutrition/report/{date}", api.withSession(api.getNutrientReport))
	if habitStore != nil {
		mux.HandleFunc("GET /v1/habits", api.withSession(api.listHabits))
		mux.HandleFunc("PUT /v1/habits/{id}", api.withSession(api.createSimpleHabit))
		mux.HandleFunc("PUT /v1/habits/{id}/compound", api.withSession(api.createCompoundHabit))
		mux.HandleFunc("GET /v1/habits/{id}/history", api.withSession(api.getHabitHistory))
		mux.HandleFunc("PUT /v1/habits/{id}/goals/{date}", api.withSession(api.setHabitGoal))
		mux.HandleFunc("GET /v1/habits/{id}/parts", api.withSession(api.getHabitDayParts))
		mux.HandleFunc("PUT /v1/habits/{id}/completions/{completion_id}", api.withSession(api.recordHabitCompletion))
		mux.HandleFunc("PUT /v1/habits/{id}/parts/{part_id}/completions/{date}", api.withSession(api.recordHabitPartCompletion))
	}
	if diaryStore != nil {
		mux.HandleFunc("GET /v1/diary/days", api.withSession(api.listDiaryDays))
		mux.HandleFunc("GET /v1/diary/days/{date}", api.withSession(api.getDiaryDay))
		mux.HandleFunc("PUT /v1/diary/days/{date}/title", api.withSession(api.saveDiaryDayTitle))
		mux.HandleFunc("PUT /v1/diary/days/{date}/entries/{entry_id}", api.withSession(api.recordDiaryEntry))
		mux.HandleFunc("PUT /v1/diary/days/{date}/entries/{entry_id}/clarifications/{clarification_id}", api.withSession(api.recordDiaryClarification))
	}
	if wellbeingStore != nil {
		mux.HandleFunc("GET /v1/wellbeing/days/{date}", api.withSession(api.getWellbeingDay))
		mux.HandleFunc("PUT /v1/wellbeing/days/{date}/entries/{entry_id}", api.withSession(api.recordWellbeingEntry))
	}
	mux.HandleFunc("GET /v1/sync/snapshot", api.withSession(api.syncSnapshot))
	mux.HandleFunc("GET /v1/sync/changes", api.withSession(api.syncChanges))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

type apiError struct {
	Code              string                       `json:"code"`
	Field             string                       `json:"field,omitempty"`
	Current           *nutrition.Meal              `json:"current,omitempty"`
	ReceiptID         string                       `json:"receipt_id,omitempty"`
	TimeCount         *nutrition.CurrentStockCount `json:"time_count,omitempty"`
	RequiresExactTime bool                         `json:"requires_exact_time,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, err error) {
	status, response := apiErrorResponse(err)
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, response)
}

func apiErrorResponse(err error) (int, apiError) {
	var conflict nutrition.VersionConflict
	var receiptConflict nutrition.ReceiptConflict
	var invalidReceipt nutrition.InvalidReceipt
	var invalidStock nutrition.InvalidStockInput
	var invalidReading nutrition.InvalidPackageReading
	var replacementTiming nutrition.StockDebitReplacementNeedsTiming
	switch {
	case errors.Is(err, accounts.ErrUnauthorized):
		return http.StatusUnauthorized, apiError{Code: "unauthorized"}
	case errors.As(err, &conflict):
		return http.StatusConflict, apiError{Code: "revision_conflict", Current: &conflict.Current}
	case errors.As(err, &receiptConflict):
		return http.StatusConflict, apiError{Code: "receipt_payload_conflict", ReceiptID: receiptConflict.ReceiptID}
	case errors.As(err, &invalidReceipt):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: invalidReceipt.Field}
	case errors.As(err, &invalidStock):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: invalidStock.Field}
	case errors.As(err, &invalidReading):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: invalidReading.Field}
	case errors.Is(err, nutrition.ErrOperationReuse):
		return http.StatusConflict, apiError{Code: "operation_id_reused"}
	case errors.Is(err, nutrition.ErrNotFound):
		return http.StatusNotFound, apiError{Code: "meal_not_found"}
	case errors.Is(err, habits.ErrNotFound):
		return http.StatusNotFound, apiError{Code: "habit_not_found"}
	case errors.Is(err, nutrition.ErrReceiptNotFound):
		return http.StatusNotFound, apiError{Code: "receipt_not_found"}
	case errors.Is(err, nutrition.ErrReceiptItemNotFound):
		return http.StatusNotFound, apiError{Code: "receipt_item_not_found"}
	case errors.Is(err, nutrition.ErrReceiptInFuture):
		return http.StatusConflict, apiError{Code: "receipt_in_future"}
	case errors.Is(err, nutrition.ErrManualPurchaseInFuture):
		return http.StatusConflict, apiError{Code: "purchase_in_future"}
	case errors.Is(err, nutrition.ErrManualProductUnresolved):
		return http.StatusConflict, apiError{Code: "manual_product_unresolved"}
	case errors.Is(err, nutrition.ErrStockLotNotFound):
		return http.StatusNotFound, apiError{Code: "stock_lot_not_found"}
	case errors.Is(err, nutrition.ErrStockLotNeedsCountCheck):
		return http.StatusConflict, apiError{Code: "stock_lot_needs_count_check"}
	case errors.Is(err, nutrition.ErrStockLotAlreadyFinished):
		return http.StatusConflict, apiError{Code: "stock_lot_already_finished"}
	case errors.Is(err, nutrition.ErrStockLotExpiryConflict):
		return http.StatusConflict, apiError{Code: "stock_lot_expiry_conflict"}
	case errors.Is(err, nutrition.ErrStockCountNotFound):
		return http.StatusNotFound, apiError{Code: "stock_count_not_found"}
	case errors.Is(err, nutrition.ErrPreparedBatchNotFound):
		return http.StatusNotFound, apiError{Code: "prepared_batch_not_found"}
	case errors.Is(err, nutrition.ErrPreparedBatchPlanChanged):
		return http.StatusConflict, apiError{Code: "prepared_batch_plan_changed"}
	case errors.Is(err, nutrition.ErrPreparedBatchYieldUnknown):
		return http.StatusConflict, apiError{Code: "prepared_batch_yield_unknown"}
	case errors.Is(err, nutrition.ErrInsufficientPreparedBatch):
		return http.StatusConflict, apiError{Code: "insufficient_prepared_batch"}
	case errors.Is(err, nutrition.ErrPreparedFractionLimit):
		return http.StatusConflict, apiError{Code: "prepared_fraction_limit"}
	case errors.Is(err, nutrition.ErrPreparedPortionRequiresFraction):
		return http.StatusConflict, apiError{Code: "prepared_portion_requires_fraction"}
	case errors.Is(err, nutrition.ErrRepeatWeighedMealRequired):
		return http.StatusConflict, apiError{Code: "weighed_meal_required"}
	case errors.Is(err, nutrition.ErrMealHasNoPreparedPortion):
		return http.StatusConflict, apiError{Code: "meal_has_no_prepared_portion"}
	case errors.Is(err, nutrition.ErrStockCountConflict):
		return http.StatusConflict, apiError{Code: "stock_count_conflict"}
	case errors.Is(err, nutrition.ErrStockUnitMismatch):
		return http.StatusConflict, apiError{Code: "stock_unit_mismatch"}
	case errors.Is(err, nutrition.ErrStockProductMismatch):
		return http.StatusConflict, apiError{Code: "stock_product_mismatch"}
	case errors.Is(err, nutrition.ErrInsufficientStock):
		return http.StatusConflict, apiError{Code: "insufficient_stock"}
	case errors.Is(err, nutrition.ErrStockDebitNotPending):
		return http.StatusConflict, apiError{Code: "stock_debit_not_pending"}
	case errors.Is(err, nutrition.ErrStockDebitAlreadyCompleted):
		return http.StatusConflict, apiError{Code: "stock_debit_already_completed"}
	case errors.As(err, &replacementTiming):
		return http.StatusConflict, apiError{
			Code:              "stock_timing_confirmation_required",
			TimeCount:         new(nutrition.StockCountObservation(replacementTiming.Count)),
			RequiresExactTime: replacementTiming.RequiresExactTime,
		}
	case errors.Is(err, nutrition.ErrStockTimingConfirmationRequired):
		return http.StatusConflict, apiError{Code: "stock_timing_confirmation_required"}
	case errors.Is(err, nutrition.ErrProductNotFound):
		return http.StatusNotFound, apiError{Code: "product_not_found"}
	case errors.Is(err, nutrition.ErrNutrientSearchNotFound):
		return http.StatusNotFound, apiError{Code: "nutrient_search_not_found"}
	case errors.Is(err, nutrition.ErrNutrientSearchNeedsIdentity):
		return http.StatusConflict, apiError{Code: "product_identity_required"}
	case errors.Is(err, nutrition.ErrPackageReadingNotFound):
		return http.StatusNotFound, apiError{Code: "package_reading_not_found"}
	case errors.Is(err, nutrition.ErrPackageIdentityMismatch):
		return http.StatusConflict, apiError{Code: "package_identity_mismatch"}
	case errors.Is(err, nutrition.ErrProductGTINConflict):
		return http.StatusConflict, apiError{Code: "product_gtin_conflict"}
	case errors.Is(err, nutrition.ErrInvalidProduct):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "name"}
	case errors.Is(err, nutrition.ErrInvalidProductIdentity):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "identity"}
	case errors.Is(err, nutrition.ErrInvalidPurchasedProductQuery):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "q"}
	case errors.Is(err, nutrition.ErrProductCompositionNotFound):
		return http.StatusNotFound, apiError{Code: "composition_version_not_found"}
	case errors.Is(err, nutrition.ErrInvalidProductComposition), errors.Is(err, nutrition.ErrInvalidProductNutrient):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "composition"}
	case errors.Is(err, nutrition.ErrMealProteinConflict):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "protein_mg_per_100g"}
	case errors.Is(err, nutrition.ErrInvalidVoiceTranscript):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "voice_transcript"}
	case errors.Is(err, nutrition.ErrInvalidMealConsumedAt):
		return http.StatusBadRequest, apiError{Code: "invalid_request", Field: "consumed_at"}
	case errors.Is(err, nutrition.ErrSnapshotRequired):
		return http.StatusGone, apiError{Code: "snapshot_required"}
	default:
		return http.StatusInternalServerError, apiError{Code: "storage_error"}
	}
}

func invalid(w http.ResponseWriter, field string) {
	writeJSON(w, http.StatusBadRequest, apiError{Code: "invalid_request", Field: field})
}

func readOperation(w http.ResponseWriter, r *http.Request) (string, bool) {
	operation := r.Header.Get("Idempotency-Key")
	if !operationPattern.MatchString(operation) {
		invalid(w, "Idempotency-Key")
		return "", false
	}
	return operation, true
}

func readCommand(w http.ResponseWriter, r *http.Request, input any) (string, bool) {
	operation, ok := readOperation(w, r)
	return operation, ok && readJSON(w, r, input, 4096)
}

func readJSON(w http.ResponseWriter, r *http.Request, input any, limit int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return false
	}
	return true
}

func readEmptyBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
	if err != nil || len(body) != 0 {
		invalid(w, "body")
		return false
	}
	return true
}

func validDate(raw string) bool {
	date, err := time.Parse(time.DateOnly, raw)
	return err == nil && date.Year() > 0 && date.Format(time.DateOnly) == raw
}

func validGrams(grams int) bool { return grams > 0 && grams <= 100000 }

func parseMealConsumedAt(raw *string) (*time.Time, bool) {
	if raw == nil {
		return nil, true
	}
	// Go accepts non-RFC 3339 offsets and fractions when decoding time.Time.
	consumedAt, err := time.Parse(time.RFC3339Nano, *raw)
	if err != nil || !consumedAtPattern.MatchString(*raw) {
		return nil, false
	}
	return &consumedAt, true
}

func (a api) createMeal(w http.ResponseWriter, r *http.Request, account string) {
	var body struct {
		nutrition.CreateMeal
		ConsumedAt *string `json:"consumed_at"`
	}
	operation, ok := readOperation(w, r)
	if !ok || !readJSON(w, r, &body, mealBodyLimitBytes) {
		return
	}
	consumedAt, valid := parseMealConsumedAt(body.ConsumedAt)
	if !valid {
		invalid(w, "consumed_at")
		return
	}
	input := body.CreateMeal
	input.ConsumedAt = consumedAt
	if field := normalizeCreateMeal(&input); field != "" {
		invalid(w, field)
		return
	}
	meal, err := a.store.Create(r.Context(), account, operation, input)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/meals/"+meal.ID)
	writeJSON(w, http.StatusCreated, meal)
}

func normalizeCreateMeal(input *nutrition.CreateMeal) string {
	input.Name = strings.TrimSpace(input.Name)
	switch {
	case !validMealName(input.Name):
		return "name"
	case !validDate(input.Date):
		return "date"
	case !validGrams(input.Grams):
		return "grams"
	case input.ProteinMgPer100g != nil && (*input.ProteinMgPer100g < 0 || *input.ProteinMgPer100g > 100000):
		return "protein_mg_per_100g"
	}
	if input.CompositionVersionID != nil {
		versionID, valid := normalizeUUID(*input.CompositionVersionID)
		if !valid {
			return "composition_version_id"
		}
		input.CompositionVersionID = &versionID
	}
	if input.ProductID != nil {
		productID, valid := normalizeUUID(*input.ProductID)
		if !valid {
			return "product_id"
		}
		input.ProductID = &productID
	}
	if input.StockDebit != nil {
		lotID, valid := normalizeUUID(input.StockDebit.LotID)
		if !valid {
			return "stock_debit.lot_id"
		}
		input.StockDebit.LotID = lotID
	}
	return ""
}

func validMealName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 160 && !strings.ContainsRune(name, 0)
}

func (a api) correctPortion(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	var input nutrition.CorrectPortion
	operation, ok := readOperation(w, r)
	if !ok || !readJSON(w, r, &input, mealBodyLimitBytes) {
		return
	}
	if field := invalidPortionField(input); field != "" {
		invalid(w, field)
		return
	}
	meal, err := a.store.Correct(r.Context(), account, operation, id, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}

func invalidPortionField(input nutrition.CorrectPortion) string {
	switch {
	case !validGrams(input.Grams):
		return "grams"
	case input.Revision < 1:
		return "revision"
	default:
		return ""
	}
}

func (a api) deleteMeal(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	operation, ok := readOperation(w, r)
	if !ok {
		return
	}
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	revision, ok := queryInteger(query, "revision")
	if !ok || revision == 0 {
		invalid(w, "revision")
		return
	}
	if err := a.store.Delete(r.Context(), account, operation, id, revision); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func readMealID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrNotFound)
		return "", false
	}
	return id, true
}

func normalizeUUID(raw string) (string, bool) {
	id := strings.ToLower(raw)
	return id, uuidPattern.MatchString(id)
}

func (a api) getMeal(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	meal, err := a.store.Meal(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meal)
}

func (a api) getHistory(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	history, err := a.store.History(r.Context(), account, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, history)
}

func (a api) getSummary(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	summary, err := a.store.Summary(r.Context(), account, date)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (a api) getDayMeals(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	meals, err := a.store.DayMeals(r.Context(), account, date)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meals)
}

func (a api) getWeekSummary(w http.ResponseWriter, r *http.Request, account string) {
	summary, err := a.store.WeekSummary(r.Context(), account, r.PathValue("date"))
	if errors.Is(err, nutrition.ErrInvalidWeekDate) {
		invalid(w, "date")
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
