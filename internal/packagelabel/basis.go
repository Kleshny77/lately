package packagelabel

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

type basisValue struct {
	milli int64
	unit  string
}

type basisSelection struct {
	value     basisValue
	present   bool
	ambiguous bool
}

func (selection *basisSelection) add(value basisValue) {
	if selection.present && selection.value != value {
		selection.ambiguous = true
	}
	selection.value = value
	selection.present = true
}

var basisMarker = regexp.MustCompile(`(?:^|[ (\[/|;,:=–—-])((?:per|на|в|in)(?: |:|$))`)

var basisPhrase = regexp.MustCompile(`^(?:(?:per|на|в|in) )?(?:(` + printedNumber + `) *)?` +
	`(servings?|pieces?|packages?|packs?|grams?|milliliters?|millilitres?|порцию|порции|порция|порций|` +
	`штуку|штуки|штука|штук|шт\.?|упаковку|упаковке|упаковки|упаковка|упаковок|граммов|грамма|грамм|мл|ml|г|g)` +
	`(?:$|[ )\]/|;,:.])`)

var servingNote = regexp.MustCompile(`^\((?:` + printedNumber + `) *(?:g|ml|г|мл)\)$`)

var panelHeadings = []string{
	"nutrition facts", "nutrition information", "nutritional information", "nutrition declaration", "nutrition",
	"nutrition values", "nutritional values", "typical values", "amount", "nutrient",
	"пищевая ценность", "питательная ценность", "средние значения пищевой ценности",
	"энергетическая и пищевая ценность", "пищевая и энергетическая ценность", "количество",
}

func (result *basisSelection) observeHeading(line string) {
	marker := basisMarker.FindStringSubmatchIndex(line)
	if marker == nil {
		*result = basisSelection{}
		return
	}
	value, end, valid := parseBasis(line[marker[2]:])
	// Accept the whole declaration. A range, parallel column, or unidentified
	// suffix can change what the displayed numbers refer to.
	if !valid || !validBasisHeadingTail(line[marker[2]+end:], value.unit) {
		result.ambiguous = true
		return
	}
	result.add(value)
}

func validBasisHeadingTail(tail, unit string) bool {
	note := strings.Trim(tail, " :.")
	if unit == "serving" && (servingNote.MatchString(note) || servingNote.MatchString(strings.TrimSuffix(note, ")"))) {
		return true
	}
	switch strings.Trim(tail, " :.)]") {
	case "", "продукта", "содержится", "содержатся", "продукта содержится", "продукта содержатся", "product", "products", "of product":
		return true
	}
	return false
}

func isPanelBasisReset(text string) bool {
	if text == "" {
		return true
	}
	for _, section := range []string{"ingredients", "ingredient list", "состав", "net weight", "масса нетто", "directions", "способ приготовления"} {
		if tail, found := strings.CutPrefix(text, section); found &&
			(tail == "" || strings.ContainsRune(" :", rune(tail[0]))) {
			return true
		}
	}
	return false
}

func isPanelBasisLine(line string) bool {
	line = strings.TrimLeft(line, "([ ")
	if marker := basisMarker.FindStringSubmatchIndex(line); marker != nil && marker[2] == 0 {
		return true
	}
	for _, heading := range panelHeadings {
		tail, found := strings.CutPrefix(line, heading)
		first, _ := utf8.DecodeRuneInString(tail)
		if found && (tail == "" || strings.ContainsRune(" :([/|;=,.–—-", first)) {
			return true
		}
	}
	return false
}

func parseBasis(text string) (basisValue, int, bool) {
	match := basisPhrase.FindStringSubmatchIndex(text)
	if match == nil {
		return basisValue{}, 0, false
	}
	label := text[match[4]:match[5]]
	var unit string
	switch label {
	case "g", "г", "gram", "grams", "грамм", "грамма", "граммов":
		unit = "g"
	case "ml", "мл", "milliliter", "milliliters", "millilitre", "millilitres":
		unit = "ml"
	case "serving", "servings", "порцию", "порции", "порция", "порций":
		unit = "serving"
	case "piece", "pieces", "штуку", "штуки", "штука", "штук", "шт.", "шт":
		unit = "piece"
	default:
		unit = "package"
	}
	if match[2] == -1 {
		if unit == "g" || unit == "ml" {
			return basisValue{}, 0, false
		}
		return basisValue{milli: 1000, unit: unit}, match[5], true
	}
	milli, valid := printedMilli(text[match[2]:match[3]])
	return basisValue{milli: milli, unit: unit}, match[5], valid && milli > 0
}

func parseBareBasis(text string) (basisValue, bool) {
	value, end, valid := parseBasis(text)
	return value, valid && end == len(text) && (value.unit == "g" || value.unit == "ml")
}

func splitOwnBasis(text string) (string, basisSelection) {
	markers := basisMarker.FindAllStringSubmatchIndex(text, -1)
	if len(markers) == 0 {
		if slash := strings.LastIndex(text, "/"); slash >= 0 {
			if value, valid := parseBareBasis(strings.TrimSpace(text[slash+1:])); valid {
				return text[:slash], basisSelection{value: value, present: true}
			}
		}
		return text, basisSelection{}
	}
	start := markers[0][2]
	before := strings.TrimSpace(text[:start])
	value, end, valid := parseBasis(text[start:])
	if !valid || len(markers) > 1 {
		return strings.TrimRight(before, " (,;"), basisSelection{present: true, ambiguous: true}
	}
	after := strings.TrimSpace(text[start+end:])
	if strings.HasSuffix(before, "(") && strings.HasPrefix(after, ")") {
		before = strings.TrimSpace(strings.TrimSuffix(before, "("))
		after = strings.TrimSpace(strings.TrimPrefix(after, ")"))
	}
	var selection basisSelection
	selection.add(value)
	if strings.Trim(before, " :=,;") == "" {
		return after, selection
	}
	if after == "" || after == "продукта" || after == "of product" || (value.unit == "serving" && servingNote.MatchString(after)) {
		return strings.TrimRight(before, " ,;"), selection
	}
	return strings.TrimRight(before, " (,;"), basisSelection{present: true, ambiguous: true}
}
