package packagelabel

import (
	"strings"
	"testing"
)

func TestExtractNutritionFactsFromNutAndBerry(t *testing.T) {
	lines := []string{
		"Nutrition Facts",
		"Serving size: About 3 Tbsp (32g)",
		"Amount per serving",
		"Calories 160",
		"Dietary Fiber 2g 7%",
		"Protein 4g",
		"Iron 0.6mg 4%",
		"Vitamin D 0.7mcg 4%",
		"Sodium 0mg 0%",
	}
	assertClaims(t, Extract([]Panel{{Side: "back", Text: strings.Join(lines, "\n")}}), []Claim{
		pointClaim(1, 4, lines[3], "energy", "kcal", 160_000, "serving", 1_000),
		pointClaim(1, 5, lines[4], "fiber", "g", 2_000, "serving", 1_000),
		pointClaim(1, 6, lines[5], "protein", "g", 4_000, "serving", 1_000),
		pointClaim(1, 7, lines[6], "iron", "mg", 600, "serving", 1_000),
		pointClaim(1, 8, lines[7], "vitamin_d", "ug", 700, "serving", 1_000),
		pointClaim(1, 9, lines[8], "sodium", "mg", 0, "serving", 1_000),
	})
}

func TestExtractNutritionFactsAllowsBlankLinesAndExplicitDailyValueSuffix(t *testing.T) {
	const text = "Nutrition Facts:\r\n\r\n8 servings per container\r\nServing Size: about 3 tbsp (32 g)\r\n \r\nAmount per serving:\r\n\r\n" +
		"  Calories 0  \r\n\r\n% Daily Value*\r\n" +
		"Dietary Fiber 2 g 7 % DV\r\n\r\nVitamin D 0.7 mcg 4% Daily Value*"
	assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{
		pointClaim(1, 8, "  Calories 0  ", "energy", "kcal", 0, "serving", 1_000),
		pointClaim(1, 11, "Dietary Fiber 2 g 7 % DV", "fiber", "g", 2_000, "serving", 1_000),
		pointClaim(1, 13, "Vitamin D 0.7 mcg 4% Daily Value*", "vitamin_d", "ug", 700, "serving", 1_000),
	})
}

func TestExtractNutritionFactsDoesNotInferIncompleteOrMixedBasis(t *testing.T) {
	const calories = "Calories 160"
	const fiber = "Dietary Fiber 2 g 7%"
	for _, headings := range []string{
		"Amount per serving",
		"Nutrition Facts\nServing size: About 3 Tbsp (32g)",
		"Nutrition Facts\nAmount per serving | per container",
		"Nutrition Facts\nAmount per serving\nPer 100 g",
		"Nutrition Facts\nAmount per 100 g",
		"Nutrition Facts\nAmount per 2 servings",
	} {
		t.Run(strings.ReplaceAll(headings, "\n", "/"), func(t *testing.T) {
			lines := strings.Count(headings, "\n") + 1
			assertClaims(t, Extract([]Panel{{Text: headings + "\n" + calories + "\n" + fiber}}), []Claim{
				reviewClaim(1, lines+1, calories, "energy", reasonAmount),
				reviewClaim(1, lines+2, fiber, "fiber", reasonAmount),
			})
		})
	}
}

func TestExtractNutritionFactsRejectsUnsafeNumericRows(t *testing.T) {
	for _, test := range []struct{ line, code string }{
		{"Iron 4%", "iron"},
		{"Iron 0.6 4%", "iron"},
		{"Iron 0.6–0.8mg 4%", "iron"},
		{"Iron 0.6mg 1.2mg 4%", "iron"},
		{"Iron 0.6mg 4% 8%", "iron"},
		{"Iron 0.6mg 4% more iron", "iron"},
		{"Iron 0.6mg 4% per 100g", "iron"},
		{"Calories 160 7%", "energy"},
		{"Calories 160–170", "energy"},
		{"Energy 160", "energy"},
		{"Энергетическая ценность 160", "energy"},
	} {
		t.Run(test.line, func(t *testing.T) {
			assertClaims(t, Extract([]Panel{{Text: "Nutrition Facts\nAmount per serving\n" + test.line}}),
				[]Claim{reviewClaim(1, 3, test.line, test.code, reasonAmount)})
		})
	}
}

func TestExtractNutritionFactsResetsAtNewPanelOrSection(t *testing.T) {
	const calories = "Calories 160"
	const fiber = "Dietary Fiber 2g 7%"
	for _, section := range []string{
		"Nutrition Facts",
		"Ingredients: raisins and nuts",
		"Пищевая ценность на 100 г",
		"Supplement Facts",
		"Drug Facts: active ingredients",
		"*The % Daily Value (DV) tells you how much a nutrient in a serving contributes to a daily diet.",
		"* The % Daily Value (DV) tells you how much a nutrient in a serving contributes to a daily diet.",
	} {
		t.Run(section, func(t *testing.T) {
			assertClaims(t, Extract([]Panel{{Text: "Nutrition Facts\nAmount per serving\n" + section + "\n\n" + calories + "\n" + fiber}}),
				[]Claim{reviewClaim(1, 5, calories, "energy", reasonAmount), reviewClaim(1, 6, fiber, "fiber", reasonAmount)})
		})
	}
	assertClaims(t, Extract([]Panel{
		{Text: "Nutrition Facts\nAmount per serving\n" + calories},
		{Text: "Amount per serving\n" + calories + "\n" + fiber},
	}), []Claim{
		pointClaim(1, 3, calories, "energy", "kcal", 160_000, "serving", 1_000),
		reviewClaim(2, 2, calories, "energy", reasonAmount),
		reviewClaim(2, 3, fiber, "fiber", reasonAmount),
	})
}

func TestExtractNutritionFactsDoesNotCarryValuesIntoAdjacentText(t *testing.T) {
	const calories = "Calories 560"
	const sodiumWithDV = "Sodium 180mg 8%"
	const sodium = "Sodium 180mg"
	for _, nextBlock := range []struct {
		text        string
		calorieLine int
	}{
		{"\nRecipe (makes 4 servings)", 6},
		{"Recipe (makes 4 servings)", 5},
		{"\nPreparation notes", 6},
		{"Preparation instructions:", 5},
		{"Cooking instructions", 5},
		{"Preparation and serving suggestions", 5},
	} {
		t.Run(nextBlock.text, func(t *testing.T) {
			text := "Nutrition Facts\nAmount per serving\nProtein 4g\n" + nextBlock.text +
				"\n" + calories + "\n" + sodiumWithDV + "\n" + sodium
			assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{
				pointClaim(1, 3, "Protein 4g", "protein", "g", 4_000, "serving", 1_000),
				reviewClaim(1, nextBlock.calorieLine, calories, "energy", reasonAmount),
				reviewClaim(1, nextBlock.calorieLine+1, sodiumWithDV, "sodium", reasonAmount),
				reviewClaim(1, nextBlock.calorieLine+2, sodium, "sodium", reasonMissing),
			})
		})
	}
}

func TestExtractNutritionFactsPreservesBasisAcrossUnsupportedQuantityRows(t *testing.T) {
	lines := []string{
		"Nutrition Facts",
		"Amount per serving",
		"Protein 4g",
		"Monounsaturated Fat 5g",
		"",
		"Includes 10g Added Sugars 20%",
		"Sodium 0mg 0%",
	}
	assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), []Claim{
		pointClaim(1, 3, lines[2], "protein", "g", 4_000, "serving", 1_000),
		pointClaim(1, 7, lines[6], "sodium", "mg", 0, "serving", 1_000),
	})
}

func TestExtractNutritionFactsDoesNotInheritAcrossMixedDailyValueColumns(t *testing.T) {
	lines := []string{
		"Nutrition Facts",
		"Amount per serving",
		"% Daily Value per serving | % Daily Value per container",
		"Iron 0.6mg 4%",
		"Protein 4g",
		"Sodium 3mg per serving",
		"Nutrition Facts",
		"Amount per serving",
		"% Daily Value*",
		"Iron 0.6mg 4%",
	}
	assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), []Claim{
		reviewClaim(1, 4, lines[3], "iron", reasonAmount),
		reviewClaim(1, 5, lines[4], "protein", reasonAmbiguous),
		pointClaim(1, 6, lines[5], "sodium", "mg", 3_000, "serving", 1_000),
		pointClaim(1, 10, lines[9], "iron", "mg", 600, "serving", 1_000),
	})
}

func TestExtractNutritionFactsDoesNotInheritAcrossVisibleColumnBreaks(t *testing.T) {
	const iron = "Iron 0.6mg 4%"
	for _, headings := range []string{
		"Amount per serving\nAs packaged (30g) | As prepared (60g)",
		"Amount per serving\nAs packaged | As prepared",
		"Serving size (30g) | (60g)\nAmount per serving",
	} {
		t.Run(headings, func(t *testing.T) {
			text := "Nutrition Facts\n" + headings + "\n" + iron + "\nProtein 4g"
			assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{
				reviewClaim(1, 4, iron, "iron", reasonAmount),
				reviewClaim(1, 5, "Protein 4g", "protein", reasonAmbiguous),
			})
		})
	}
}

func TestExtractNutritionFactsKeepsBasisThroughRecognizedOCRNoise(t *testing.T) {
	for _, test := range []struct {
		name  string
		noise []string
	}{
		{"detached percentage", []string{"0%"}},
		{"detached percentage with more than three digits", []string{"1000%"}},
		{"damaged cholesterol row", []string{"Cholesteroi Umg"}},
		{"retained OCR fragment", []string{"0%", "Cholesteroi Umg"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			lines := []string{"Nutrition Facts", "Amount per serving", "Calories 160", "Trans Fat 0g"}
			want := []Claim{
				pointClaim(1, 3, "Calories 160", "energy", "kcal", 160_000, "serving", 1_000),
				pointClaim(1, 4, "Trans Fat 0g", "trans_fat", "g", 0, "serving", 1_000),
			}
			for _, noise := range test.noise {
				lines = append(lines, noise)
				if noise == "Cholesteroi Umg" {
					want = append(want, reviewClaim(1, len(lines), noise, "cholesterol", reasonAmount))
				}
			}
			line := len(lines) + 1
			lines = append(lines, "Sodium 0mg 0%", "Dietary Fiber 2g 7%", "Protein 4g")
			want = append(want,
				pointClaim(1, line, "Sodium 0mg 0%", "sodium", "mg", 0, "serving", 1_000),
				pointClaim(1, line+1, "Dietary Fiber 2g 7%", "fiber", "g", 2_000, "serving", 1_000),
				pointClaim(1, line+2, "Protein 4g", "protein", "g", 4_000, "serving", 1_000),
			)
			assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), want)
		})
	}
}

func TestExtractNutritionFactsOCRNoiseCannotResolveMixedColumns(t *testing.T) {
	const text = "Nutrition Facts\nAmount per serving\n% Daily Value per serving | % Daily Value per container\n" +
		"0%\nCholesteroi Umg\nAmount per serving\nProtein 4g\nSodium 0mg 0%"
	assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{
		reviewClaim(1, 5, "Cholesteroi Umg", "cholesterol", reasonAmount),
		reviewClaim(1, 7, "Protein 4g", "protein", reasonAmbiguous),
		reviewClaim(1, 8, "Sodium 0mg 0%", "sodium", reasonAmount),
	})
}

func TestExtractNutritionFactsOCRNoiseCannotCrossTableBoundary(t *testing.T) {
	for _, boundary := range []string{"Ingredients: almonds", "Cooking instructions", "0% 0%"} {
		t.Run(boundary, func(t *testing.T) {
			text := "Nutrition Facts\nAmount per serving\n" + boundary +
				"\n0%\nCholesteroi Umg\nSodium 0mg 0%\nProtein 4g"
			assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{
				reviewClaim(1, 6, "Sodium 0mg 0%", "sodium", reasonAmount),
				reviewClaim(1, 7, "Protein 4g", "protein", reasonMissing),
			})
		})
	}
}
