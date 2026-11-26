package packagelabel

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

const printedNumber = `(?:[0-9]+(?:[.,][0-9]{1,3})?|[.,][0-9]{1,3})`
const printedUnit = `(?:мкг|мг|г|ккал|кдж|mcg|µg|μg|ug|mg|g|kcal|kj)`

var pointAmount = regexp.MustCompile(`^(` + printedNumber + `) *(` + printedUnit + `)?$`)
var rangeAmount = regexp.MustCompile(`^(` + printedNumber + `) *(` + printedUnit + `)? *(?:[-‐‑‒–—]|to |до +) *(` + printedNumber + `) *(` + printedUnit + `)?$`)
var toleranceAmount = regexp.MustCompile(`^\( *(` + printedNumber + `) *± *(` + printedNumber + `) *\) *(` + printedUnit + `)$`)
var commaUnit = regexp.MustCompile(`^, *(` + printedUnit + `)(?:$|[ :=,;])`)
var parenthesizedUnit = regexp.MustCompile(`^\((` + printedUnit + `)\)`)
var parenthesizedEnergyUnits = regexp.MustCompile(`^\((kj|kcal|кдж|ккал) */ *(kj|kcal|кдж|ккал)\)`)
var decimalOrThousands = regexp.MustCompile(`^[1-9][0-9]{0,2}[.,][0-9]{3}$`)

type amountValue struct {
	unit            string
	point, min, max *int64
}

func printedMilli(number string) (int64, bool) {
	// A single separator can represent either the decimal point or thousands.
	if decimalOrThousands.MatchString(number) {
		return 0, false
	}
	whole, decimal, _ := strings.Cut(strings.Replace(number, ",", ".", 1), ".")
	if len(decimal) > 3 {
		return 0, false
	}
	value, err := strconv.ParseInt(whole+decimal+strings.Repeat("0", 3-len(decimal)), 10, 64)
	return value, err == nil
}

func normalizeAmountUnit(unit string) string {
	switch unit {
	case "г":
		return "g"
	case "мг":
		return "mg"
	case "мкг", "mcg", "µg", "μg":
		return "ug"
	case "ккал":
		return "kcal"
	case "кдж":
		return "kj"
	default:
		return unit
	}
}

func validAmountUnit(unit string, energy bool) bool {
	if energy {
		return unit == "kcal" || unit == "kj"
	}
	return unit == "g" || unit == "mg" || unit == "ug"
}

func trimLabelSeparator(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, ":") || strings.HasPrefix(text, "=") {
		return strings.TrimSpace(text[1:])
	}
	for _, separator := range []string{"- ", "– ", "— "} {
		if after, removed := strings.CutPrefix(text, separator); removed {
			return strings.TrimSpace(after)
		}
	}
	return text
}

func parseAmounts(text string, energy bool) []amountValue {
	text = trimLabelSeparator(text)
	if energy {
		if amounts, matched := parseEnergyPair(text); matched {
			return amounts
		}
	}
	declaredUnit := ""
	for _, unitPattern := range []*regexp.Regexp{commaUnit, parenthesizedUnit} {
		if match := unitPattern.FindStringSubmatchIndex(text); match != nil {
			declaredUnit = normalizeAmountUnit(text[match[2]:match[3]])
			text = trimLabelSeparator(strings.TrimLeft(text[match[1]:], ",;"))
			break
		}
	}
	if amount, valid := parseSingleAmount(text, declaredUnit, energy); valid {
		return []amountValue{amount}
	}
	return nil
}

func parseSingleAmount(text, declaredUnit string, energy bool) (amountValue, bool) {
	if point := pointAmount.FindStringSubmatch(text); point != nil {
		unit, valid := agreeAmountUnits(declaredUnit, normalizeAmountUnit(point[2]), "", energy)
		value, exact := printedMilli(point[1])
		return amountValue{unit: unit, point: new(value)}, valid && exact
	}
	if bounds := rangeAmount.FindStringSubmatch(text); bounds != nil {
		unit, valid := agreeAmountUnits(declaredUnit, normalizeAmountUnit(bounds[2]), normalizeAmountUnit(bounds[4]), energy)
		min, minExact := printedMilli(bounds[1])
		max, maxExact := printedMilli(bounds[3])
		return amountValue{unit: unit, min: new(min), max: new(max)}, valid && minExact && maxExact && min <= max
	}
	if tolerance := toleranceAmount.FindStringSubmatch(text); tolerance != nil {
		unit, valid := agreeAmountUnits(declaredUnit, normalizeAmountUnit(tolerance[3]), "", energy)
		center, centerExact := printedMilli(tolerance[1])
		radius, radiusExact := printedMilli(tolerance[2])
		if valid && centerExact && radiusExact && radius <= center && radius <= math.MaxInt64-center {
			return amountValue{unit: unit, min: new(center - radius), max: new(center + radius)}, true
		}
	}
	return amountValue{}, false
}

func agreeAmountUnits(declared, first, second string, energy bool) (string, bool) {
	unit := declared
	for _, printed := range []string{first, second} {
		if printed == "" {
			continue
		}
		if unit != "" && unit != printed {
			return "", false
		}
		unit = printed
	}
	return unit, validAmountUnit(unit, energy)
}

func parseEnergyPair(text string) ([]amountValue, bool) {
	var firstUnit, secondUnit string
	if match := parenthesizedEnergyUnits.FindStringSubmatchIndex(text); match != nil {
		firstUnit = normalizeAmountUnit(text[match[2]:match[3]])
		secondUnit = normalizeAmountUnit(text[match[4]:match[5]])
		text = trimLabelSeparator(text[match[1]:])
	}
	left, right, found := strings.Cut(text, "/")
	if !found {
		left, right, found = strings.Cut(text, ";")
	}
	if !found && strings.HasSuffix(text, ")") {
		if paren := strings.Index(text, "("); paren > 0 {
			left, right, found = text[:paren], strings.TrimSuffix(text[paren+1:], ")"), true
		}
	}
	if !found {
		return nil, firstUnit != ""
	}
	first, validFirst := parseSingleAmount(strings.TrimSpace(left), firstUnit, true)
	second, validSecond := parseSingleAmount(strings.TrimSpace(right), secondUnit, true)
	if !validFirst || !validSecond || first.unit == second.unit {
		return nil, true
	}
	return []amountValue{first, second}, true
}
