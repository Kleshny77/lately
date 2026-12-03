package httpapi

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"lately/internal/nutrition"
)

const mealExportMaxDays = 7

func (a api) exportMeals(w http.ResponseWriter, r *http.Request, account string) {
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	from, ok := mealExportDate(query["from"])
	if !ok {
		invalid(w, "from")
		return
	}
	to, ok := mealExportDate(query["to"])
	if !ok || to.Before(from) || to.After(from.AddDate(0, 0, mealExportMaxDays-1)) {
		invalid(w, "to")
		return
	}
	if len(query) != 2 {
		invalid(w, "query")
		return
	}
	fromDate, toDate := query.Get("from"), query.Get("to")
	entries, err := a.store.MealsForExport(r.Context(), account, fromDate, toDate)
	if err != nil {
		writeError(w, err)
		return
	}
	content, err := mealExportCSV(entries)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="lately-meals-%s-%s.csv"`, fromDate, toDate))
	_, _ = w.Write(content)
}

func mealExportDate(values []string) (time.Time, bool) {
	if len(values) != 1 {
		return time.Time{}, false
	}
	date, err := time.Parse(time.DateOnly, values[0])
	return date, err == nil && date.Year() > 0 && date.Format(time.DateOnly) == values[0]
}

func mealExportCSV(entries []nutrition.MealExportEntry) ([]byte, error) {
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	header := []string{
		"meal_id", "date", "recorded_at_utc", "consumed_at_utc", "name", "portion_grams",
		"portion_unit", "portion_quantity_min", "portion_quantity_max", "portion_source_text",
		"prepared_fraction_numerator", "prepared_fraction_denominator", "energy_kcal", "protein_g",
		"protein_estimate_min_g", "protein_estimate_max_g", "fat_g", "carbohydrate_g",
	}
	if err := writer.Write(header); err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := writer.Write(mealExportRow(entry)); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	return buffer.Bytes(), writer.Error()
}

func mealExportRow(entry nutrition.MealExportEntry) []string {
	meal := entry.Meal
	var consumedAt, grams, protein string
	if meal.ConsumedAt != nil {
		consumedAt = meal.ConsumedAt.Format(time.RFC3339Nano)
	}
	if meal.Grams > 0 {
		grams = strconv.Itoa(meal.Grams)
	}
	if meal.ProteinMg != nil {
		protein = mealExportDecimalFromMilli(int64(*meal.ProteinMg))
	}
	var unit, quantityMin, quantityMax, sourceText, numerator, denominator string
	estimate := meal.EstimatedProteinMg
	if household := meal.HouseholdPortion; household != nil {
		unit = household.Unit
		quantityMin = mealExportDecimalFromMilli(household.QuantityMinMilli)
		quantityMax = mealExportDecimalFromMilli(household.QuantityMaxMilli)
		sourceText = spreadsheetMealText(household.SourceText)
		estimate = household.EstimatedProteinMg
	}
	if prepared := meal.PreparedPortion; prepared != nil {
		numerator = strconv.FormatInt(prepared.Fraction.Numerator, 10)
		denominator = strconv.FormatInt(prepared.Fraction.Denominator, 10)
	}
	var proteinMin, proteinMax string
	if estimate != nil {
		proteinMin = mealExportDecimalFromMilli(estimate.Min)
		proteinMax = mealExportDecimalFromMilli(estimate.Max)
	}
	return []string{
		meal.ID, meal.Date, meal.RecordedAt.Format(time.RFC3339Nano), consumedAt, spreadsheetMealText(meal.Name), grams,
		unit, quantityMin, quantityMax, sourceText, numerator, denominator,
		entry.EnergyKcal, protein, proteinMin, proteinMax, entry.FatG, entry.CarbohydrateG,
	}
}

func mealExportDecimalFromMilli(amount int64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%d.%03d", amount/1000, amount%1000), "0"), ".")
}

func spreadsheetMealText(value string) string {
	// CSV quoting keeps the field together. A leading apostrophe also marks it as text in spreadsheets.
	for _, char := range value {
		if unicode.IsControl(char) || strings.ContainsRune("=+-@＝＋－＠", char) {
			return "'" + value
		}
		if !unicode.IsSpace(char) && !unicode.Is(unicode.Cf, char) {
			break
		}
	}
	return value
}
