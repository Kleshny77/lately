package packagelabel

import (
	"regexp"
	"strings"
)

const (
	russianNutritionHeading = "пищевая ценность "
	russianEnergyHeading    = "энергетическая ценность "
)

var russianMacroLabel = regexp.MustCompile(`^(жир(?:а|ы)?|бел(?:ка|ки|ок)|углевод(?:ов|ы)) *[-–—](?: (.*)|$)$`)

var russianMacroCodes = map[string]string{
	"жир": "fat", "жира": "fat", "жиры": "fat",
	"белок": "protein", "белка": "protein", "белки": "protein",
	"углеводы": "carbohydrate", "углеводов": "carbohydrate",
}

type russianMacroField struct {
	code   string
	amount string
	line   int
}

// readRussianNutritionParagraph handles the explicit heading and, at most,
// its immediately adjacent continuation. Quote always refers to a physical line.
func readRussianNutritionParagraph(text string, lines []string, panel, startLine int) ([]Claim, int, bool) {
	heading, tail, ok := strings.Cut(text, ":")
	if !ok {
		return nil, 0, false
	}
	basisText, macros := strings.CutPrefix(heading, russianNutritionHeading)
	if !macros {
		basisText, ok = strings.CutPrefix(heading, russianEnergyHeading)
		if !ok || strings.TrimSpace(tail) != "" {
			return nil, 0, false
		}
	}
	if !strings.HasPrefix(basisText, "на ") {
		return nil, 0, false
	}
	basisText = strings.TrimSpace(basisText)
	basis, end, valid := parseBasis(basisText)
	validBasis := valid && end == len(basisText) && basis == (basisValue{milli: 100000, unit: "g"})

	next := ""
	if len(lines) > 1 {
		next = normalized(lines[1])
	}
	if !macros {
		return readRussianEnergyContinuation(next, lines, panel, startLine, basis, validBasis)
	}

	fields := parseRussianMacroFields(tail, 0)
	if len(fields) == 0 {
		return nil, 0, false
	}
	consumed := 0
	last := &fields[len(fields)-1]
	if last.amount == "" && startsPrintedNumber(next) {
		amount, remainder, _ := strings.Cut(strings.ReplaceAll(next, ":", ";"), ";")
		continued := parseRussianMacroFields(remainder, 1)
		if len(continued) > 0 {
			// A second labelled field confirms this is a continuation of the
			// nutrient paragraph, rather than an unrelated bare weight.
			last.amount, last.line = amount, 1
			fields = append(fields, continued...)
			consumed = 1
			validBasis = validBasis && !ambiguousParagraphBasis(next)
		}
	}
	validBasis = validBasis && !ambiguousParagraphBasis(tail)
	var claims []Claim
	for _, field := range fields {
		claim := russianParagraphClaim(panel, startLine+field.line, lines[field.line], field.code)
		amount := strings.TrimSuffix(strings.TrimSpace(field.amount), ".")
		amounts := parseAmounts(amount, false)
		if !validBasis {
			claim.Reason = reasonAmbiguous
		} else if len(amounts) == 1 && amounts[0].unit == "g" && amounts[0].point != nil && *amounts[0].point <= basis.milli {
			claims = appendAmountClaims(claims, claim, basis, amounts)
			continue
		}
		claims = append(claims, claim)
	}
	return claims, consumed, true
}

func parseRussianMacroFields(text string, line int) []russianMacroField {
	var fields []russianMacroField
	for part := range strings.SplitSeq(strings.ReplaceAll(text, ":", ";"), ";") {
		match := russianMacroLabel.FindStringSubmatch(strings.TrimSpace(part))
		if match == nil {
			break
		}
		fields = append(fields, russianMacroField{code: russianMacroCodes[match[1]], amount: strings.TrimSpace(match[2]), line: line})
	}
	return fields
}

func readRussianEnergyContinuation(text string, lines []string, panel, startLine int, basis basisValue, validBasis bool) ([]Claim, int, bool) {
	if !startsPrintedNumber(text) {
		claim := russianParagraphClaim(panel, startLine, lines[0], "energy")
		return []Claim{claim}, 0, true
	}
	claim := russianParagraphClaim(panel, startLine+1, lines[1], "energy")
	sentence, following, _ := strings.Cut(text, ". ")
	amounts := parseAmounts(strings.TrimSuffix(sentence, "."), true)
	if !validBasis || ambiguousParagraphBasis(sentence) || energyTailHasBasis(following) {
		claim.Reason = reasonAmbiguous
	} else if len(amounts) > 0 {
		return appendAmountClaims(nil, claim, basis, amounts), 1, true
	}
	return []Claim{claim}, 1, true
}

func russianParagraphClaim(panel, line int, quote, code string) Claim {
	return Claim{
		PanelIndex: panel, LineNumber: line, Quote: strings.TrimSuffix(quote, "\r"),
		NutrientCode: code, Status: statusNeedsReview, Reason: reasonAmount,
	}
}

func startsPrintedNumber(text string) bool {
	return len(text) > 0 && '0' <= text[0] && text[0] <= '9'
}

func ambiguousParagraphBasis(text string) bool {
	return strings.ContainsRune(text, '|') || basisMarker.MatchString(text)
}

// An extra printed basis can qualify the amount even after a sentence break.
// "На" followed by a number also signals a qualifier when its unit is unreadable.
func energyTailHasBasis(text string) bool {
	if strings.ContainsRune(text, '|') {
		return true
	}
	for _, marker := range basisMarker.FindAllStringSubmatchIndex(text, -1) {
		basisText := text[marker[2]:]
		if _, _, valid := parseBasis(basisText); valid {
			return true
		}
		if quantity, declared := strings.CutPrefix(basisText, "на "); declared && startsPrintedNumber(quantity) {
			return true
		}
	}
	return false
}
