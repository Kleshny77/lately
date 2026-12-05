package nutrition

import (
	"math/big"
	"regexp"
	"strings"

	"lately/internal/packagelabel"
)

type confirmationPoint struct {
	amount    *big.Rat
	sourceURL string
	conflict  bool
}

type confirmationBounds struct {
	min *big.Rat
	max *big.Rat
}

func (bounds confirmationBounds) permits(amount *big.Rat) bool {
	return bounds.min == nil || amount.Cmp(bounds.min) >= 0 && amount.Cmp(bounds.max) <= 0
}

var confirmableNutrientCodes = [...]string{"carbohydrate", "energy", "fat", "protein"}

func isAutoConfirmNutrient(code string) bool {
	switch code {
	case "carbohydrate", "energy", "fat", "protein":
		return true
	default:
		return false
	}
}

func confirmedNutrientEvidence(identity *ProductIdentity, reading *PackageReading, results []ExternalNutrientResult) []ProductNutrientInput {
	if identity == nil || identity.Variant == nil || identity.Variant.PackageUnit != "g" ||
		identity.Variant.PackageQuantityMilli <= 0 {
		return nil
	}
	local, bounds := packageConfirmationEvidence(identity, reading)
	official := make(map[string]confirmationPoint)
	if externalNutrientIdentity(identity) {
		for _, result := range results {
			if !result.OfficialLabel || result.Status != "found" || !validProductNutrientSource(result.SourceURL) {
				continue
			}
			for _, candidate := range result.Nutrients {
				if !isAutoConfirmNutrient(candidate.NutrientCode) || candidate.BasisUnit != "g" || candidate.BasisMilli != proteinBasisMilliGrams {
					continue
				}
				amount := normalizedConfirmationAmount(candidate.NutrientCode, candidate.Unit, candidate.AmountMilli, candidate.BasisMilli)
				addConfirmationPoint(official, candidate.NutrientCode, amount, result.SourceURL)
			}
		}
	}

	var accepted []ProductNutrientInput
	for _, code := range confirmableNutrientCodes {
		point, hasLocal := local[code]
		if !hasLocal {
			point = official[code]
		}
		if point.amount == nil || point.conflict || !bounds[code].permits(point.amount) {
			continue
		}
		if input, ok := storeConfirmationPoint(code, point); ok {
			accepted = append(accepted, input)
		}
	}
	return accepted
}

func addConfirmationPoint(points map[string]confirmationPoint, code string, amount *big.Rat, sourceURL string) {
	if amount == nil {
		return
	}
	previous, exists := points[code]
	if !exists {
		points[code] = confirmationPoint{amount: amount, sourceURL: sourceURL}
		return
	}
	if previous.amount.Cmp(amount) != 0 {
		previous.conflict = true
	} else if sourceURL < previous.sourceURL {
		previous.sourceURL = sourceURL
	}
	points[code] = previous
}

func normalizedConfirmationAmount(code, unit string, amount, gramBasis int64) *big.Rat {
	_, divisor := preparedNutrientScale(code, unit)
	if amount < 0 || gramBasis <= 0 || divisor == 0 {
		return nil
	}
	value := big.NewRat(amount, divisor)
	value.Mul(value, big.NewRat(proteinBasisMilliGrams, gramBasis))
	if code != "energy" && value.Cmp(big.NewRat(100, 1)) > 0 {
		return nil
	}
	return value
}

func storeConfirmationPoint(code string, point confirmationPoint) (ProductNutrientInput, bool) {
	input := ProductNutrientInput{NutrientCode: code, BasisUnit: "g", BasisMilli: proteinBasisMilliGrams, SourceURL: point.sourceURL}
	units := []string{"g", "mg", "ug"}
	if code == "energy" {
		units = []string{"kcal"}
	}
	for _, unit := range units {
		_, scale := preparedNutrientScale(code, unit)
		amount := new(big.Rat).Mul(point.amount, big.NewRat(scale, 1))
		if amount.IsInt() && amount.Num().IsInt64() {
			input.Unit, input.AmountMilli = unit, new(amount.Num().Int64())
			return input, true
		}
	}
	// Compare exact densities before rounding them to the smallest storage unit.
	input.Unit = units[len(units)-1]
	_, scale := preparedNutrientScale(code, input.Unit)
	amount := roundPreparedAmount(new(big.Rat).Mul(point.amount, big.NewRat(scale, 1)))
	if !amount.IsInt64() || amount.Sign() == 0 {
		return ProductNutrientInput{}, false
	}
	input.AmountMilli = new(amount.Int64())
	return input, true
}

func packageConfirmationEvidence(identity *ProductIdentity, reading *PackageReading) (map[string]confirmationPoint, map[string]confirmationBounds) {
	if reading == nil || reading.Identity.Variant == nil || identity.GTIN != reading.Identity.GTIN ||
		*variantKey(identity.Variant) != *variantKey(reading.Identity.Variant) {
		return nil, nil
	}
	type readValue struct {
		claim  packagelabel.Claim
		bounds confirmationBounds
		point  bool
		url    string
	}
	var values []readValue
	calorieRows := make(map[[2]int]bool)
	for _, claim := range reading.Claims {
		if !isAutoConfirmNutrient(claim.NutrientCode) || claim.Status != "extracted" || claim.BasisMilli == nil ||
			claim.PanelIndex < 1 || claim.PanelIndex > len(reading.Panels) || claim.LineNumber < 1 {
			continue
		}
		panel := reading.Panels[claim.PanelIndex-1]
		if !validProductNutrientSource(panel.SourceURL) {
			continue
		}
		gramBasis := packageConfirmationBasis(reading, claim)
		min, max, point := packageConfirmationAmounts(claim)
		if min == nil || max == nil {
			continue
		}
		lower := normalizedConfirmationAmount(claim.NutrientCode, claim.Unit, *min, gramBasis)
		upper := normalizedConfirmationAmount(claim.NutrientCode, claim.Unit, *max, gramBasis)
		if lower == nil || upper == nil || lower.Cmp(upper) > 0 {
			continue
		}
		if claim.NutrientCode == "energy" && claim.Unit == "kcal" {
			calorieRows[[2]int{claim.PanelIndex, claim.LineNumber}] = true
		}
		values = append(values, readValue{claim: claim, bounds: confirmationBounds{min: lower, max: upper}, point: point, url: panel.SourceURL})
	}
	points := make(map[string]confirmationPoint)
	ranges := make(map[string]confirmationBounds)
	for _, value := range values {
		claim := value.claim
		// A single row can print both kcal and the rounded kJ equivalent.
		if claim.NutrientCode == "energy" && claim.Unit == "kj" && calorieRows[[2]int{claim.PanelIndex, claim.LineNumber}] {
			continue
		}
		if value.point {
			addConfirmationPoint(points, claim.NutrientCode, value.bounds.min, value.url)
			continue
		}
		// A range cannot supply a point. Intersect all ranges so that they can
		// rule out an otherwise exact point from the same package or the catalogue.
		bounds := ranges[claim.NutrientCode]
		if bounds.min == nil || value.bounds.min.Cmp(bounds.min) > 0 {
			bounds.min = value.bounds.min
		}
		if bounds.max == nil || value.bounds.max.Cmp(bounds.max) < 0 {
			bounds.max = value.bounds.max
		}
		ranges[claim.NutrientCode] = bounds
	}
	return points, ranges
}

func packageConfirmationAmounts(claim packagelabel.Claim) (min, max *int64, point bool) {
	if claim.AmountMilli == nil {
		return claim.MinMilli, claim.MaxMilli, false
	}
	if claim.MinMilli != nil || claim.MaxMilli != nil {
		return nil, nil, false
	}
	return claim.AmountMilli, claim.AmountMilli, true
}

func packageConfirmationBasis(reading *PackageReading, claim packagelabel.Claim) int64 {
	switch claim.BasisUnit {
	case "g":
		return *claim.BasisMilli
	case "package":
		if *claim.BasisMilli == 1000 {
			return reading.Identity.Variant.PackageQuantityMilli
		}
	case "serving":
		if *claim.BasisMilli == 1000 {
			return declaredConfirmationServingMass(reading, claim)
		}
	}
	return 0
}

const servingMassNumber = `[0-9]+(?:[.,][0-9]{1,3})?`

var (
	servingMassSuffix       = regexp.MustCompile(`(?:^|[ :])(?:per serving|на порцию) +\((` + servingMassNumber + `) *(?:g|г)\)[:.]?$`)
	servingMassHeading      = regexp.MustCompile(`^(?:amount )?(?:per serving|на порцию)[:.]?$`)
	servingMassGramsHeading = regexp.MustCompile(`^(?:amount )?(?:per serving|на порцию) +\((` + servingMassNumber + `) *(?:g|г)\)[:.]?$`)
	servingSizeGrams        = regexp.MustCompile(`^serving size[ :]+(?:(` + servingMassNumber + `) *g|[^()]+ \((` + servingMassNumber + `) *g\))$`)
	ambiguousServingMass    = regexp.MustCompile(`^[1-9][0-9]{0,2}[.,][0-9]{3}$`)
)

func declaredConfirmationServingMass(reading *PackageReading, claim packagelabel.Claim) int64 {
	maximum := reading.Identity.Variant.PackageQuantityMilli
	text := normalizedServingLine(claim.Quote)
	if inline := servingMassSuffix.FindStringSubmatch(text); inline != nil {
		return parseConfirmationServingGramMass(inline[1], maximum)
	}
	lines := strings.Split(reading.Panels[claim.PanelIndex-1].Text, "\n")
	if claim.LineNumber > len(lines) || normalizedServingLine(lines[claim.LineNumber-1]) != text {
		return 0
	}
	claimLines := make(map[int]bool)
	for _, entry := range reading.Claims {
		if entry.PanelIndex == claim.PanelIndex {
			claimLines[entry.LineNumber] = true
		}
	}
	for index := claim.LineNumber - 2; index >= 0; index-- {
		line := normalizedServingLine(lines[index])
		if line == "" || line == "% daily value" || line == "%dv" || claimLines[index+1] {
			continue
		}
		if heading := servingMassGramsHeading.FindStringSubmatch(line); heading != nil {
			return parseConfirmationServingGramMass(heading[1], maximum)
		}
		if index > 0 && servingMassHeading.MatchString(line) {
			if size := servingSizeGrams.FindStringSubmatch(normalizedServingLine(lines[index-1])); size != nil {
				return parseConfirmationServingGramMass(size[1]+size[2], maximum)
			}
		}
		break
	}
	return 0
}

func normalizedServingLine(line string) string {
	return strings.ToLower(strings.Join(strings.Fields(line), " "))
}

func parseConfirmationServingGramMass(raw string, maximum int64) int64 {
	if ambiguousServingMass.MatchString(raw) {
		return 0
	}
	value, valid := new(big.Rat).SetString(strings.ReplaceAll(raw, ",", "."))
	if !valid {
		return 0
	}
	value.Mul(value, big.NewRat(1000, 1))
	if !value.IsInt() || !value.Num().IsInt64() || value.Sign() <= 0 || value.Num().Int64() > maximum {
		return 0
	}
	return value.Num().Int64()
}
