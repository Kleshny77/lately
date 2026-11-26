package fooddatacentral

import (
	"encoding/json"
	"math/big"
	"regexp"
	"strings"
	"time"

	"lately/internal/nutrition"
)

const (
	gramsMilli          = 1_000
	nutrientBasisMilliG = 100 * gramsMilli
	maxDecimalLength    = 64
)

var (
	decimalNumber   = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,2})?$`)
	declaredWeight  = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?) *(kg|g|oz|lb)$`)
	preparedServing = regexp.MustCompile(`(?i)\b(prepared|reconstituted|diluted)\b`)
)

type searchPage struct {
	TotalHits   *int        `json:"totalHits"`
	TotalPages  *int        `json:"totalPages"`
	CurrentPage int         `json:"currentPage"`
	Foods       []searchHit `json:"foods"`
}

type searchHit struct {
	ID              int64  `json:"fdcId"`
	GTIN            string `json:"gtinUpc"`
	DataType        string `json:"dataType"`
	PublicationDate string `json:"publicationDate"`
	PublishedDate   string `json:"publishedDate"`
	MarketCountry   string `json:"marketCountry"`
}

func (hit searchHit) publicationDay() time.Time {
	if hit.PublicationDate == "" {
		return publicationDay(hit.PublishedDate)
	}
	day := publicationDay(hit.PublicationDate)
	if hit.PublishedDate != "" && !day.Equal(publicationDay(hit.PublishedDate)) {
		return time.Time{}
	}
	return day
}

func (page searchPage) valid() bool {
	if page.TotalHits == nil || page.TotalPages == nil || page.CurrentPage != 1 || *page.TotalHits < len(page.Foods) ||
		len(page.Foods) > searchPageSize || *page.TotalPages < 0 {
		return false
	}
	for _, hit := range page.Foods {
		if hit.ID <= 0 || hit.DataType == "" {
			return false
		}
	}
	return true
}

func (page searchPage) complete() bool {
	return *page.TotalHits == len(page.Foods) &&
		((*page.TotalHits == 0 && *page.TotalPages == 0) || (*page.TotalHits > 0 && *page.TotalPages == 1))
}

type searchRevision struct {
	id            int64
	published     time.Time
	earlier       map[int64]time.Time
	marketCountry string
}

func (page searchPage) latestExactRevision(code string, today time.Time) (*searchRevision, bool) {
	occurrences := make(map[int64]int, len(page.Foods))
	for _, hit := range page.Foods {
		occurrences[hit.ID]++
	}
	revision := searchRevision{earlier: make(map[int64]time.Time)}
	tiedLatest := false
	for _, hit := range page.Foods {
		if hit.DataType != "Branded" || !matchesGTIN(hit.GTIN, code) {
			continue
		}
		day := hit.publicationDay()
		if day.IsZero() || day.After(today) || occurrences[hit.ID] > 1 ||
			!consistentMarketCountry(&revision.marketCountry, hit.MarketCountry) {
			return nil, true
		}
		revision.earlier[hit.ID] = day
		switch {
		case revision.id == 0 || day.After(revision.published):
			revision.id, revision.published, tiedLatest = hit.ID, day, false
		case day.Equal(revision.published):
			tiedLatest = true
		}
	}
	if revision.id == 0 || tiedLatest {
		return nil, tiedLatest
	}
	delete(revision.earlier, revision.id)
	return &revision, false
}

type foodRevision struct {
	ID              int64  `json:"fdcId"`
	PublicationDate string `json:"publicationDate"`
	GTIN            string `json:"gtinUpc"`
	DataType        string `json:"dataType"`
	MarketCountry   string `json:"marketCountry"`
}

type brandedFood struct {
	ID               int64           `json:"fdcId"`
	GTIN             string          `json:"gtinUpc"`
	DataType         string          `json:"dataType"`
	Description      string          `json:"description"`
	BrandName        string          `json:"brandName"`
	BrandOwner       string          `json:"brandOwner"`
	PackageWeight    string          `json:"packageWeight"`
	PublicationDate  string          `json:"publicationDate"`
	DiscontinuedDate string          `json:"discontinuedDate"`
	ServingSize      json.RawMessage `json:"servingSize"`
	ServingSizeUnit  string          `json:"servingSizeUnit"`
	HouseholdServing string          `json:"householdServingFullText"`
	PreparationState string          `json:"preparationStateCode"`
	FoodNutrients    []foodNutrient  `json:"foodNutrients"`
	FoodUpdateLog    []foodRevision  `json:"foodUpdateLog"`
	MarketCountry    string          `json:"marketCountry"`
}

func (food brandedFood) matchesCurrentRevision(revision searchRevision, code string, variant *nutrition.ProductVariant) bool {
	brand := normalizeLabel(food.BrandName)
	if brand == "" {
		brand = normalizeLabel(food.BrandOwner)
	}
	if food.ID != revision.id || food.DataType != "Branded" || !matchesGTIN(food.GTIN, code) ||
		strings.TrimSpace(food.DiscontinuedDate) != "" || brand != normalizeLabel(variant.Brand) ||
		normalizeLabel(food.Description) != normalizeLabel(variant.Name) {
		return false
	}
	weight := packageMass(food.PackageWeight)
	if weight == nil || weight.Cmp(big.NewRat(variant.PackageQuantityMilli, gramsMilli)) != 0 {
		return false
	}
	published := publicationDay(food.PublicationDate)
	if !published.Equal(revision.published) {
		return false
	}
	marketCountry := revision.marketCountry
	if !consistentMarketCountry(&marketCountry, food.MarketCountry) {
		return false
	}

	// Only the selected catalogue record can prove that other search hits are its revisions.
	requiresHistoryProof := len(revision.earlier) != 0
	var historyDates map[int64]time.Time
	if requiresHistoryProof {
		historyDates = make(map[int64]time.Time, len(food.FoodUpdateLog))
	}
	for _, history := range food.FoodUpdateLog {
		date := publicationDay(history.PublicationDate)
		if history.ID <= 0 || date.IsZero() ||
			(history.ID == food.ID && !date.Equal(published)) ||
			(history.ID != food.ID && !date.Before(published)) {
			return false
		}
		if !requiresHistoryProof {
			continue
		}
		if (history.GTIN != "" && !matchesGTIN(history.GTIN, code)) ||
			(history.DataType != "" && history.DataType != "Branded") ||
			!consistentMarketCountry(&marketCountry, history.MarketCountry) {
			return false
		}
		if observed, repeated := historyDates[history.ID]; repeated && !observed.Equal(date) {
			return false
		}
		historyDates[history.ID] = date
	}
	for id, day := range revision.earlier {
		if !historyDates[id].Equal(day) {
			return false
		}
	}
	return true
}

func consistentMarketCountry(accumulated *string, raw string) bool {
	country := normalizeLabel(raw)
	if *accumulated == "" {
		*accumulated = country
		return true
	}
	return country == "" || country == *accumulated
}

func matchesGTIN(raw, expected string) bool {
	code, valid := nutrition.CanonicalProductGTIN(raw)
	return valid && code == expected
}

func normalizeLabel(raw string) string {
	return strings.ToLower(strings.Join(strings.Fields(raw), " "))
}

func publicationDay(raw string) time.Time {
	for _, layout := range []string{time.DateOnly, "1/2/2006"} {
		if day, err := time.Parse(layout, raw); err == nil && day.Year() > 0 {
			return day
		}
	}
	return time.Time{}
}

func packageMass(raw string) *big.Rat {
	parts := strings.Split(normalizeLabel(raw), "/")
	if len(parts) > 2 {
		return nil
	}
	first, firstMetric := printedWeight(parts[0])
	if len(parts) == 1 {
		if firstMetric {
			return first
		}
		return nil
	}
	second, secondMetric := printedWeight(parts[1])
	if first == nil || second == nil || firstMetric == secondMetric {
		return nil
	}
	metric, imperial := first, second
	if secondMetric {
		metric, imperial = second, first
	}
	// US labels can show the same mass twice, e.g. 18 oz/510 g.
	// The imperial text is only a sanity check; it never sets the package mass.
	difference := new(big.Rat).Sub(metric, imperial)
	difference.Abs(difference).Mul(difference, big.NewRat(100, 1))
	if difference.Cmp(metric) > 0 {
		return nil
	}
	return metric
}

func printedWeight(raw string) (grams *big.Rat, metric bool) {
	parts := declaredWeight.FindStringSubmatch(strings.TrimSpace(raw))
	if parts == nil {
		return nil, false
	}
	grams = decimalValue(parts[1])
	if grams == nil || grams.Sign() <= 0 {
		return nil, false
	}
	switch parts[2] {
	case "g":
		return grams, true
	case "kg":
		return grams.Mul(grams, big.NewRat(1_000, 1)), true
	case "oz":
		return grams.Mul(grams, big.NewRat(45_359_237, 1_600_000)), false
	case "lb":
		return grams.Mul(grams, big.NewRat(45_359_237, 100_000)), false
	}
	return nil, false
}

func decimalValue(raw string) *big.Rat {
	if len(raw) > maxDecimalLength || !decimalNumber.MatchString(raw) {
		return nil
	}
	value, valid := new(big.Rat).SetString(raw)
	if !valid {
		return nil
	}
	return value
}

type foodNutrient struct {
	Amount   json.RawMessage `json:"amount"`
	Nutrient struct {
		ID   int    `json:"id"`
		Unit string `json:"unitName"`
	} `json:"nutrient"`
	Derivation struct {
		Code string `json:"code"`
	} `json:"foodNutrientDerivation"`
}

var nutrientFields = []struct {
	id         int
	code, unit string
}{
	{1008, "energy", "kcal"},
	{1003, "protein", "g"},
	{1004, "fat", "g"},
	{1258, "saturated_fat", "g"},
	{2000, "sugar", "g"},
	{1079, "fiber", "g"},
	{1093, "sodium", "mg"},
	{1089, "iron", "mg"},
	{1087, "calcium", "mg"},
	{1090, "magnesium", "mg"},
	{1092, "potassium", "mg"},
	{1095, "zinc", "mg"},
	{1162, "vitamin_c", "mg"},
	{1100, "iodine", "ug"},
	{1103, "selenium", "ug"},
	{1114, "vitamin_d", "ug"},
	{1178, "vitamin_b12", "ug"},
}

func (*Client) SupportedNutrients() []string {
	codes := make([]string, 0, len(nutrientFields))
	for _, field := range nutrientFields {
		codes = append(codes, field.code)
	}
	return codes
}

func (food brandedFood) extractNutrients(packageMilliGrams int64) []nutrition.ExternalNutrientCandidate {
	serving := decimalValue(string(food.ServingSize))
	state := strings.ToUpper(strings.TrimSpace(food.PreparationState))
	if normalizeLabel(food.ServingSizeUnit) != "g" || serving == nil || serving.Sign() <= 0 ||
		(state != "" && state != "UNPREPARED") ||
		preparedServing.MatchString(food.HouseholdServing) ||
		serving.Cmp(big.NewRat(packageMilliGrams, gramsMilli)) > 0 {
		return nil
	}
	var result []nutrition.ExternalNutrientCandidate
	for _, field := range nutrientFields {
		point := food.declaredNutrientAmount(field.id, field.unit)
		if point == nil {
			continue
		}
		point.Mul(point, big.NewRat(gramsMilli, 1))
		if point.IsInt() && point.Num().IsInt64() {
			result = append(result, nutrition.ExternalNutrientCandidate{
				NutrientCode: field.code, Unit: field.unit, AmountMilli: point.Num().Int64(),
				BasisUnit: "g", BasisMilli: nutrientBasisMilliG,
			})
		}
	}
	return result
}

func (food brandedFood) declaredNutrientAmount(id int, unit string) *big.Rat {
	var agreed *big.Rat
	for _, value := range food.FoodNutrients {
		// USDA normalizes LCCS from a reported amount per serving. LCCD
		// comes from a % Daily Value, even when shown as a number in labelNutrients.
		if value.Nutrient.ID != id || value.Derivation.Code != "LCCS" {
			continue
		}
		point := decimalValue(string(value.Amount))
		if normalizeLabel(value.Nutrient.Unit) != unit || point == nil ||
			(agreed != nil && agreed.Cmp(point) != 0) {
			return nil
		}
		agreed = point
	}
	return agreed
}
