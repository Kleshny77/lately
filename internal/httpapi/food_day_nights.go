package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"lately/internal/nutrition"
)

const foodDayNightPath = "/v1/nutrition/food-day-nights/{date}"

func (a api) getFoodDayNight(w http.ResponseWriter, r *http.Request, account string) {
	if !readEmptyBody(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	result, err := a.store.GetFoodDayNight(r.Context(), account, r.PathValue("date"))
	if err != nil {
		writeFoodDayNightError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a api) setFoodDayNight(w http.ResponseWriter, r *http.Request, account string) {
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	var body struct {
		Revision *int64          `json:"revision"`
		StartsAt json.RawMessage `json:"starts_at"`
		WakesAt  json.RawMessage `json:"wakes_at"`
		TimeZone json.RawMessage `json:"time_zone"`
	}
	if !readJSON(w, r, &body, 1024) {
		return
	}
	if body.Revision == nil {
		invalid(w, "revision")
		return
	}
	start, ok := readFoodDayNightTime(body.StartsAt)
	if !ok {
		invalid(w, "starts_at")
		return
	}
	wake, ok := readFoodDayNightTime(body.WakesAt)
	if !ok {
		invalid(w, "wakes_at")
		return
	}
	var zone *string
	if err := json.Unmarshal(body.TimeZone, &zone); err != nil {
		invalid(w, "time_zone")
		return
	}
	result, err := a.store.SetFoodDayNight(r.Context(), account, nutrition.FoodDayNight{
		Date: r.PathValue("date"), Revision: *body.Revision, StartsAt: start, WakesAt: wake, TimeZone: zone,
	})
	if err != nil {
		writeFoodDayNightError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func readFoodDayNightTime(raw json.RawMessage) (*time.Time, bool) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	if value == nil {
		return nil, true
	}
	if !consumedAtPattern.MatchString(*value) {
		return nil, false
	}
	at, err := time.Parse(time.RFC3339Nano, *value)
	return &at, err == nil
}

func writeFoodDayNightError(w http.ResponseWriter, err error) {
	var invalidNight nutrition.InvalidFoodDayNight
	switch {
	case errors.As(err, &invalidNight):
		invalid(w, invalidNight.Field)
	case errors.Is(err, nutrition.ErrFoodDayNightRevisionConflict):
		writeJSON(w, http.StatusConflict, apiError{Code: "revision_conflict"})
	default:
		writeError(w, err)
	}
}
