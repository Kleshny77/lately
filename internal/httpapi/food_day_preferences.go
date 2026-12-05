package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"lately/internal/nutrition"
)

const foodDayPreferencesPath = "/v1/nutrition/food-day-preferences"

func (a api) getFoodDayPreferences(w http.ResponseWriter, r *http.Request, account string) {
	if !readEmptyBody(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	preferences, err := a.store.GetFoodDayPreferences(r.Context(), account)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preferences)
}

func (a api) setFoodDayPreferences(w http.ResponseWriter, r *http.Request, account string) {
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	var body struct {
		TimeZone *string         `json:"time_zone"`
		Bedtime  json.RawMessage `json:"bedtime"`
	}
	if !readJSON(w, r, &body, 1024) {
		return
	}
	if body.TimeZone == nil {
		invalid(w, "time_zone")
		return
	}
	var bedtime *string
	if err := json.Unmarshal(body.Bedtime, &bedtime); err != nil {
		invalid(w, "bedtime")
		return
	}
	preferences, err := a.store.SetFoodDayPreferences(r.Context(), account, nutrition.FoodDayPreferences{
		TimeZone: body.TimeZone, Bedtime: bedtime,
	})
	if err != nil {
		var invalidPreference nutrition.InvalidFoodDayPreferences
		if errors.As(err, &invalidPreference) {
			invalid(w, invalidPreference.Field)
		} else {
			writeError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, preferences)
}
