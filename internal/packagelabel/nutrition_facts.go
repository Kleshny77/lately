package packagelabel

import (
	"regexp"
	"strings"
)

var nutritionFactsServingHeading = regexp.MustCompile(`^(?:amount )?per serving(?:$|[ :(])`)
var servingsPerContainer = regexp.MustCompile(`^(?:about )?` + printedNumber + ` servings? per container$`)
var dailyValueHeading = regexp.MustCompile(`^% *(?:daily value|dv)($|[ *:(/|].*)`)
var nutritionFactsAmountToken = regexp.MustCompile(`(?:^|[ (,;:=])(` + printedNumber + `) *` + printedUnit + `(?:$|[ ),;*])`)
var detachedDailyValue = regexp.MustCompile(`^[0-9]+ *%$`)
var dailyValueSuffix = regexp.MustCompile(` +` + printedNumber + ` *%(?: *(?:dv|daily value))? *\*?$`)

func isServingSize(text string) bool {
	tail, found := strings.CutPrefix(text, "serving size")
	return found && (tail == "" || tail[0] == ':' || tail[0] == ' ')
}

func isNutritionFactsEnd(text string) bool {
	for _, title := range []string{"supplement facts", "drug facts", "recipe"} {
		if tail, found := strings.CutPrefix(text, title); found &&
			(tail == "" || strings.ContainsRune(" :(", rune(tail[0]))) {
			return true
		}
	}
	return strings.HasPrefix(strings.TrimLeft(text, "* "), "the % daily value")
}

func nutritionFactsDailyValueHeading(text string) (found, ambiguous bool) {
	match := dailyValueHeading.FindStringSubmatch(text)
	if match == nil {
		return false, false
	}
	return true, strings.Trim(match[1], " *:") != ""
}

func hasNutritionFactsAmount(text string) bool {
	for _, match := range nutritionFactsAmountToken.FindAllStringSubmatch(text, -1) {
		if _, valid := printedMilli(match[1]); valid {
			return true
		}
	}
	return false
}

func isNutritionFactsServingBasis(panel, row basisSelection) bool {
	serving := basisValue{milli: 1000, unit: "serving"}
	return panel.present && !panel.ambiguous && panel.value == serving &&
		!row.ambiguous && (!row.present || row.value == serving)
}

func parseNutritionFactsAmount(label, text string, energy, hasPercent bool) []amountValue {
	text = trimLabelSeparator(text)
	if hasPercent {
		suffix := dailyValueSuffix.FindStringIndex(text)
		if suffix == nil {
			return nil
		}
		text = text[:suffix[0]]
	} else if label != "calories" {
		return nil
	}

	point := pointAmount.FindStringSubmatch(text)
	if point == nil {
		return nil
	}
	declaredUnit := ""
	if point[2] == "" {
		if hasPercent {
			return nil
		}
		declaredUnit = "kcal"
	}
	amount, valid := parseSingleAmount(text, declaredUnit, energy)
	if !valid {
		return nil
	}
	return []amountValue{amount}
}
