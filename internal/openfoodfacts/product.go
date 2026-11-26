package openfoodfacts

import (
	"encoding/json"
	"math/big"
	"regexp"
	"strings"

	"golang.org/x/text/unicode/norm"

	"lately/internal/nutrition"
)

const (
	gramsMilli          = 1_000
	milligramsPerGram   = 1_000
	microgramsPerGram   = 1_000_000
	gramsPerKilogram    = 1_000
	nutrientBasisMilliG = 100 * gramsMilli
	maxDecimalLength    = 64
)

var (
	declaredMass            = regexp.MustCompile(`^([0-9]+(?:[.,][0-9]+)?) *(g|kg|г|кг)$`)
	decimalOrThousands      = regexp.MustCompile(`^[1-9][0-9]{0,2}[.,][0-9]{3}$`)
	structuredDecimalNumber = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,2})?$`)
	decimalPercentToken     = regexp.MustCompile(`^[0-9]+,[0-9]{1,2}%$`)
	productNameTypography   = strings.NewReplacer("’", "'", "‐", "-", "‑", "-")
)

func matchesGTIN(raw, expected string) bool {
	code, valid := nutrition.CanonicalProductGTIN(raw)
	return valid && code == expected
}

func normalizedLabel(raw string) string {
	return strings.ToLower(strings.Join(strings.Fields(raw), " "))
}

func sameProductName(first, second string) bool {
	return normalizedLabel(first) == normalizedLabel(second) ||
		normalizedProductName(first) == normalizedProductName(second)
}

func normalizedProductName(raw string) string {
	name := norm.NFC.String(normalizedLabel(norm.NFC.String(raw)))
	words := strings.Split(productNameTypography.Replace(name), " ")
	for index, word := range words {
		// Only an isolated decimal percentage admits alternate decimal punctuation.
		if decimalPercentToken.MatchString(word) {
			words[index] = strings.Replace(word, ",", ".", 1)
		}
	}
	return strings.Join(words, " ")
}

func (p *product) matchesVariant(variant *nutrition.ProductVariant) bool {
	if normalizedLabel(p.Brands) != normalizedLabel(variant.Brand) || p.ProductQuantityUnit != "g" {
		return false
	}
	printed := declaredMass.FindStringSubmatch(normalizedLabel(p.Quantity))
	if printed == nil || decimalOrThousands.MatchString(printed[1]) {
		return false
	}
	scale := int64(gramsMilli)
	if printed[2] == "kg" || printed[2] == "кг" {
		scale *= gramsPerKilogram
	}
	declared, validDeclared := exactScaledNumber(strings.Replace(printed[1], ",", ".", 1), scale)
	derived, validDerived := exactScaledNumber(quantityNumber(p.ProductQuantity), gramsMilli)
	return validDeclared && validDerived && declared == variant.PackageQuantityMilli && derived == declared &&
		sameProductName(p.Name, variant.Name)
}

func quantityNumber(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return string(raw)
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func exactScaledNumber(raw string, scale int64) (int64, bool) {
	value := decimalValue(raw)
	if value == nil {
		return 0, false
	}
	value.Mul(value, big.NewRat(scale, 1))
	if !value.IsInt() || !value.Num().IsInt64() {
		return 0, false
	}
	return value.Num().Int64(), true
}

func decimalValue(raw string) *big.Rat {
	if len(raw) > maxDecimalLength || !structuredDecimalNumber.MatchString(raw) {
		return nil
	}
	value, valid := new(big.Rat).SetString(raw)
	if !valid {
		return nil
	}
	return value
}

type nutritionInputSet struct {
	Preparation string                   `json:"preparation"`
	Per         string                   `json:"per"`
	PerQuantity json.RawMessage          `json:"per_quantity"`
	PerUnit     *string                  `json:"per_unit"`
	Source      string                   `json:"source"`
	Nutrients   map[string]nutrientPoint `json:"nutrients"`
}

func (set nutritionInputSet) isAsSoldPer100Grams() bool {
	if set.Preparation != "as_sold" || set.Per != "100g" ||
		(set.Source != "packaging" && set.Source != "manufacturer") ||
		(set.PerUnit != nil && *set.PerUnit != "g") {
		return false
	}
	if len(set.PerQuantity) == 0 || string(set.PerQuantity) == "null" {
		return true
	}
	quantity, valid := exactScaledNumber(quantityNumber(set.PerQuantity), 1)
	return valid && quantity == 100
}

type nutrientPoint struct {
	Value       json.RawMessage `json:"value"`
	ValueString *string         `json:"value_string"`
	Unit        string          `json:"unit"`
	Modifier    string          `json:"modifier"`
}

type nutrientField struct {
	key   string
	code  string
	unit  string
	scale int64
}

// The scale converts grams (or a declared energy unit) to thousandths of
// the selected output unit. Prefer kcal for the canonical energy code.
var nutrientFields = []nutrientField{
	{"energy-kcal", "energy", "kcal", gramsMilli},
	{"energy-kj", "energy", "kj", gramsMilli},
	{"proteins", "protein", "g", gramsMilli},
	{"fat", "fat", "g", gramsMilli},
	{"saturated-fat", "saturated_fat", "g", gramsMilli},
	{"carbohydrates", "carbohydrate", "g", gramsMilli},
	{"sugars", "sugar", "g", gramsMilli},
	{"fiber", "fiber", "g", gramsMilli},
	{"salt", "salt", "g", gramsMilli},
	{"sodium", "sodium", "mg", gramsMilli * milligramsPerGram},
	{"iron", "iron", "mg", gramsMilli * milligramsPerGram},
	{"calcium", "calcium", "mg", gramsMilli * milligramsPerGram},
	{"magnesium", "magnesium", "mg", gramsMilli * milligramsPerGram},
	{"potassium", "potassium", "mg", gramsMilli * milligramsPerGram},
	{"zinc", "zinc", "mg", gramsMilli * milligramsPerGram},
	{"vitamin-c", "vitamin_c", "mg", gramsMilli * milligramsPerGram},
	{"iodine", "iodine", "ug", gramsMilli * microgramsPerGram},
	{"selenium", "selenium", "ug", gramsMilli * microgramsPerGram},
	{"vitamin-d", "vitamin_d", "ug", gramsMilli * microgramsPerGram},
	{"vitamin-b12", "vitamin_b12", "ug", gramsMilli * microgramsPerGram},
}

func (*Client) SupportedNutrients() []string {
	codes := make([]string, 0, len(nutrientFields))
	seen := make(map[string]bool, len(nutrientFields))
	for _, field := range nutrientFields {
		if !seen[field.code] {
			codes = append(codes, field.code)
			seen[field.code] = true
		}
	}
	return codes
}

func extractNutrients(sets []nutritionInputSet, readPackaging bool) []nutrition.ExternalNutrientCandidate {
	eligible := make([]nutritionInputSet, 0, len(sets))
	for _, set := range sets {
		if set.isAsSoldPer100Grams() && (readPackaging || set.Source != "packaging") {
			eligible = append(eligible, set)
		}
	}
	candidates := make([]nutrition.ExternalNutrientCandidate, 0, len(nutrientFields))
	seen := make(map[string]bool, len(nutrientFields))
	for _, field := range nutrientFields {
		if seen[field.code] {
			continue
		}
		value, conflict := agreedNutrientValue(eligible, field)
		if conflict {
			seen[field.code] = true
		}
		// Compare exact values before checking storage precision.
		if conflict || value == nil || !value.IsInt() || !value.Num().IsInt64() {
			continue
		}
		candidates = append(candidates, nutrition.ExternalNutrientCandidate{
			NutrientCode: field.code, Unit: field.unit, AmountMilli: value.Num().Int64(),
			BasisUnit: "g", BasisMilli: nutrientBasisMilliG,
		})
		seen[field.code] = true
	}
	return candidates
}

func agreedNutrientValue(sets []nutritionInputSet, field nutrientField) (*big.Rat, bool) {
	var agreed *big.Rat
	for _, set := range sets {
		value := scaledNutrientValue(set.Nutrients[field.key], field)
		if value == nil {
			continue
		}
		if agreed != nil && agreed.Cmp(value) != 0 {
			return nil, true
		}
		agreed = value
	}
	return agreed, false
}

func scaledNutrientValue(point nutrientPoint, field nutrientField) *big.Rat {
	if strings.TrimSpace(point.Modifier) != "" {
		return nil
	}
	value := decimalValue(quantityNumber(point.Value))
	if value == nil {
		return nil
	}
	if point.ValueString != nil {
		declared := decimalValue(strings.ReplaceAll(*point.ValueString, ",", "."))
		if declared == nil || declared.Cmp(value) != 0 {
			return nil
		}
	}
	unit := normalizedLabel(point.Unit)
	if field.unit == "kj" || field.unit == "kcal" {
		if unit != field.unit {
			return nil
		}
		return value.Mul(value, big.NewRat(field.scale, 1))
	}
	switch unit {
	case "kg", "кг":
		return value.Mul(value, big.NewRat(field.scale*gramsPerKilogram, 1))
	case "g", "г":
		return value.Mul(value, big.NewRat(field.scale, 1))
	case "mg", "мг":
		return value.Mul(value, big.NewRat(field.scale, milligramsPerGram))
	case "ug", "μg", "µg", "mcg", "мкг":
		return value.Mul(value, big.NewRat(field.scale, microgramsPerGram))
	default:
		return nil
	}
}
