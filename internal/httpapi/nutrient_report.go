package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/url"

	"lately/internal/nutrition"
)

const nutrientReportCacheHeader = "X-Nutrient-Report-Cache"

func (a api) getNutrientReport(w http.ResponseWriter, r *http.Request, account string) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	days, ok := queryInteger(query, "days")
	if err != nil || len(query) != 1 || !ok || int64(int(days)) != days {
		invalid(w, "days")
		return
	}
	report, err := a.store.NutrientReport(r.Context(), account, r.PathValue("date"), int(days))
	switch {
	case errors.Is(err, nutrition.ErrInvalidReportDate):
		invalid(w, "date")
	case errors.Is(err, nutrition.ErrInvalidReportDays):
		invalid(w, "days")
	case err != nil:
		writeError(w, err)
	default:
		cacheStatus := "miss"
		if report.CacheHit {
			cacheStatus = "hit"
		}
		w.Header().Set(nutrientReportCacheHeader, cacheStatus)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, report.JSON)
	}
}
