package packagelabel

import (
	"regexp"
	"slices"
	"strings"
)

type Panel struct {
	Side        string `json:"side"`
	SourceURL   string `json:"source_url"`
	Text        string `json:"text"`
	ImageSHA256 string `json:"image_sha256,omitempty"`
}

type Claim struct {
	PanelIndex   int    `json:"panel_index"`
	LineNumber   int    `json:"line_number"`
	Quote        string `json:"quote"`
	NutrientCode string `json:"nutrient_code"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Unit         string `json:"unit,omitempty"`
	AmountMilli  *int64 `json:"amount_milli,omitempty"`
	MinMilli     *int64 `json:"min_milli,omitempty"`
	MaxMilli     *int64 `json:"max_milli,omitempty"`
	BasisMilli   *int64 `json:"basis_milli,omitempty"`
	BasisUnit    string `json:"basis_unit,omitempty"`
}

const (
	statusExtracted   = "extracted"
	statusNeedsReview = "needs_review"
	reasonMissing     = "basis_missing"
	reasonAmbiguous   = "ambiguous_basis"
	reasonAmount      = "unsupported_or_ambiguous_amount"
)

var nutrientAliases = map[string]string{
	"белки": "protein", "белок": "protein", "protein": "protein", "proteins": "protein",
	"жиры": "fat", "жир": "fat", "fat": "fat", "total fat": "fat",
	"насыщенные жиры": "saturated_fat", "насыщенные жирные кислоты": "saturated_fat", "saturated fat": "saturated_fat",
	"saturates": "saturated_fat", "of which saturates": "saturated_fat", "из них насыщенные": "saturated_fat",
	"из них насыщенные жиры": "saturated_fat", "trans fat": "trans_fat", "трансжиры": "trans_fat",
	"углеводы": "carbohydrate", "carbohydrate": "carbohydrate", "carbohydrates": "carbohydrate",
	"total carbohydrate": "carbohydrate", "total carbohydrates": "carbohydrate", "carbs": "carbohydrate",
	"сахар": "sugar", "сахара": "sugar", "из них сахара": "sugar", "sugar": "sugar", "sugars": "sugar",
	"total sugars": "sugar", "of which sugars": "sugar", "added sugars": "added_sugar", "добавленные сахара": "added_sugar",
	"сахароза": "sucrose", "сахарозы": "sucrose",
	"клетчатка": "fiber", "пищевые волокна": "fiber", "пищевые волокна (клетчатка)": "fiber",
	"fiber": "fiber", "fibre": "fiber", "dietary fiber": "fiber", "dietary fibre": "fiber",
	"энергетическая ценность": "energy", "калорийность": "energy", "энергия": "energy", "energy value": "energy",
	"energy": "energy", "calories": "energy",
	"натрий": "sodium", "sodium": "sodium", "соль": "salt", "salt": "salt",
	"железо": "iron", "iron": "iron", "йод": "iodine", "иод": "iodine", "iodine": "iodine",
	"содержание йода": "iodine", "содержание йода в соли": "iodine",
	"кальций": "calcium", "calcium": "calcium", "магний": "magnesium", "magnesium": "magnesium",
	"калий": "potassium", "potassium": "potassium", "фосфор": "phosphorus", "phosphorus": "phosphorus",
	"цинк": "zinc", "zinc": "zinc", "селен": "selenium", "selenium": "selenium",
	"медь": "copper", "copper": "copper", "марганец": "manganese", "manganese": "manganese",
	"холестерин": "cholesterol", "cholesterol": "cholesterol", "кофеин": "caffeine", "caffeine": "caffeine",
	"витамин а": "vitamin_a", "витамин a": "vitamin_a", "vitamin a": "vitamin_a",
	"витамин с": "vitamin_c", "витамин c": "vitamin_c", "vitamin c": "vitamin_c",
	"витамин д": "vitamin_d", "витамин d": "vitamin_d", "vitamin d": "vitamin_d",
	"витамин е": "vitamin_e", "витамин e": "vitamin_e", "vitamin e": "vitamin_e",
	"витамин к": "vitamin_k", "витамин k": "vitamin_k", "vitamin k": "vitamin_k",
	"витамин в1": "vitamin_b1", "витамин b1": "vitamin_b1", "vitamin b1": "vitamin_b1", "thiamin": "vitamin_b1", "тиамин": "vitamin_b1",
	"витамин в2": "vitamin_b2", "витамин b2": "vitamin_b2", "vitamin b2": "vitamin_b2", "riboflavin": "vitamin_b2", "рибофлавин": "vitamin_b2",
	"витамин в6": "vitamin_b6", "витамин b6": "vitamin_b6", "vitamin b6": "vitamin_b6",
	"витамин в12": "vitamin_b12", "витамин b12": "vitamin_b12", "vitamin b12": "vitamin_b12",
	"фолат": "folate", "фолаты": "folate", "folate": "folate", "фолиевая кислота": "folic_acid", "folic acid": "folic_acid",
}

var nutrientLinePattern = compileNutrientLinePattern()

func compileNutrientLinePattern() *regexp.Regexp {
	aliases := make([]string, 0, len(nutrientAliases))
	for alias := range nutrientAliases {
		aliases = append(aliases, regexp.QuoteMeta(alias))
	}
	slices.SortFunc(aliases, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	// Match from the start and prefer the specific label, such as "vitamin b12"
	// or "total carbohydrate", over a shorter prefix.
	return regexp.MustCompile(`^(?:[•●] *)?(?:(?:contains|содержит) |в том числе(?: *: *| ))?(` + strings.Join(aliases, "|") + `)($|[ :;,=(–—-].*)`)
}

func normalized(line string) string {
	return strings.ToLower(strings.Join(strings.Fields(line), " "))
}

// Extract reads only the supplied panel text. Panel and line indexes start at 1.
func Extract(panels []Panel) []Claim {
	claims := make([]Claim, 0)
	for panelIndex, panel := range panels {
		lines := strings.Split(panel.Text, "\n")
		var basis basisSelection
		for lineIndex, line := range lines {
			text := normalized(line)
			if isPanelBasisReset(text) {
				basis = basisSelection{}
				continue
			}
			if isPanelBasisLine(text) {
				basis.observeHeading(text)
				continue
			}
			match := nutrientLinePattern.FindStringSubmatch(text)
			if match == nil {
				continue
			}
			claim := Claim{
				PanelIndex: panelIndex + 1, LineNumber: lineIndex + 1,
				Quote: strings.TrimSuffix(line, "\r"), NutrientCode: nutrientAliases[match[1]],
				Status: statusNeedsReview,
			}
			amountText, ownBasis := splitOwnBasis(match[2])
			amounts := parseAmounts(amountText, claim.NutrientCode == "energy")
			if len(amounts) == 0 || strings.ContainsRune(text, '%') {
				claim.Reason = reasonAmount
				claims = append(claims, claim)
				continue
			}
			if !ownBasis.present {
				ownBasis = basis
			}
			if !ownBasis.present || ownBasis.ambiguous {
				claim.Reason = reasonMissing
				if ownBasis.ambiguous {
					claim.Reason = reasonAmbiguous
				}
				claims = append(claims, claim)
				continue
			}
			claim.Status = statusExtracted
			claim.BasisMilli = new(ownBasis.value.milli)
			claim.BasisUnit = ownBasis.value.unit
			for _, amount := range amounts {
				claim.Unit = amount.unit
				claim.AmountMilli, claim.MinMilli, claim.MaxMilli = amount.point, amount.min, amount.max
				claims = append(claims, claim)
			}
		}
	}
	return claims
}
