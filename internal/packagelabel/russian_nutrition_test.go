package packagelabel

import (
	"strings"
	"testing"
)

func TestExtractRyazhenkaFromRussianNutritionParagraph(t *testing.T) {
	const macrosHeading = "Пищевая ценность на 100 г: жира -"
	const energyHeading = "Энергетическая ценность на 100 г:"
	const energyLine = "58 ккал/241 кДж. Количество молочно-"
	for _, test := range []struct {
		name          string
		macroLine     string
		before, after []string
	}{
		{
			name:      "full panel punctuation",
			macroLine: "3.2 г: белка - 3.0 г: углеводов - 4,2 г.",
			before:    []string{"РЯЖЕНКА, МАССОВАЯ", "ДОЛЯ ЖИРА 3,2 %", "Состав: топленое молоко, закваска"},
			after: []string{
				"4690502005083",
				"кислых микроорганизмов - не менее 200 г",
				"1х10' КОЕ/г.",
				"1 % от средней суточной потребности в энергии для взрослого населения (10 467 кДж/",
				"2500 ккал) на порцию 200 г продукта.",
			},
		},
		{
			name:      "cropped punctuation",
			macroLine: "3,2 г; белка - 3,0 г; углеводов - 4,2 г.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			lines := append(test.before, macrosHeading, test.macroLine, energyHeading, energyLine)
			lines = append(lines, test.after...)
			base := len(test.before) + 1
			assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), []Claim{
				pointClaim(1, base+1, test.macroLine, "fat", "g", 3200, "g", 100000),
				pointClaim(1, base+1, test.macroLine, "protein", "g", 3000, "g", 100000),
				pointClaim(1, base+1, test.macroLine, "carbohydrate", "g", 4200, "g", 100000),
				pointClaim(1, base+3, energyLine, "energy", "kcal", 58000, "g", 100000),
				pointClaim(1, base+3, energyLine, "energy", "kj", 241000, "g", 100000),
			})
		})
	}
}

func TestExtractRussianNutritionParagraphDoesNotBridgeOtherText(t *testing.T) {
	inline := "  Пищевая ценность на 100 г: жира — 3,2 г; белка —"
	continuation := "  3 г; углеводов — 4,2 г."
	energy := "Энергетическая ценность на 100 г:"
	assertClaims(t, Extract([]Panel{{Text: strings.Join([]string{
		inline, continuation,
		"Белки 5 г",
		energy, "", "58 ккал/241 кДж",
		"Пищевая ценность на 100 г: жира -", "200 г",
	}, "\r\n")}}), []Claim{
		pointClaim(1, 1, inline, "fat", "g", 3200, "g", 100000),
		pointClaim(1, 2, continuation, "protein", "g", 3000, "g", 100000),
		pointClaim(1, 2, continuation, "carbohydrate", "g", 4200, "g", 100000),
		reviewClaim(1, 3, "Белки 5 г", "protein", reasonMissing),
		reviewClaim(1, 4, energy, "energy", reasonAmount),
		reviewClaim(1, 7, "Пищевая ценность на 100 г: жира -", "fat", reasonAmount),
	})
}

func TestExtractRussianNutritionParagraphRejectsConflictingBasisAndUnits(t *testing.T) {
	for _, test := range []struct {
		name, label, next, nutrient, reason string
	}{
		{"parallel mass and volume", "Пищевая ценность на 100 г | на 100 мл: белка - 3 г", "", "protein", reasonAmbiguous},
		{"portion repeated in body", "Пищевая ценность на 100 г: белка - 3 г на порцию 200 г", "", "protein", reasonAmbiguous},
		{"energy serving in continuation", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж на порцию 200 г", "energy", reasonAmbiguous},
		{"energy serving after stop", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж. На порцию 200 г", "energy", reasonAmbiguous},
		{"energy serving after prose", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж. Значения приведены на порцию 200 г", "energy", reasonAmbiguous},
		{"energy serving in quantity", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж. Количество на порцию 200 г", "energy", reasonAmbiguous},
		{"energy unrecognized basis abbreviation", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж. На 200 гр.", "energy", reasonAmbiguous},
		{"energy unreadable basis unit", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж. На 200 с:", "energy", reasonAmbiguous},
		{"energy column", "Энергетическая ценность на 100 г:", "58 ккал/241 кДж | 116 ккал/482 кДж", "energy", reasonAmbiguous},
		{"energy conflicting heading", "Энергетическая ценность на 100 г / на 100 мл:", "58 ккал/241 кДж.", "energy", reasonAmbiguous},
		{"unreadable basis", "Пищевая ценность на 100 с: белка - 3 г", "", "protein", reasonAmbiguous},
		{"fat with energy unit", "Пищевая ценность на 100 г: жира - 3,2 ккал", "", "fat", reasonAmount},
		{"macrograms only", "Пищевая ценность на 100 г: жира - 3,2 мг", "", "fat", reasonAmount},
		{"energy wrong unit", "Энергетическая ценность на 100 г:", "58 г/241 кДж.", "energy", reasonAmount},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, quote, line := test.label, test.label, 1
			if test.next != "" {
				text += "\n" + test.next
				quote, line = test.next, 2
			}
			assertClaims(t, Extract([]Panel{{Text: text}}), []Claim{reviewClaim(1, line, quote, test.nutrient, test.reason)})
		})
	}
}

func TestExtractRussianEnergyPreservesEstablishedBasis(t *testing.T) {
	const nutrition = "Пищевая ценность на 100 г:"
	const energy = "Энергетическая ценность на 100 г:"
	const energyValues = "58 ккал/241 кДж. В продукте есть молочнокислые культуры."
	const protein = "Белки 3 г"

	t.Run("heading with no amount", func(t *testing.T) {
		assertClaims(t, Extract([]Panel{{Text: strings.Join([]string{nutrition, energy, protein}, "\n")}}), []Claim{
			reviewClaim(1, 2, energy, "energy", reasonAmount),
			pointClaim(1, 3, protein, "protein", "g", 3000, "g", 100000),
		})
	})
	t.Run("isolated complete energy values", func(t *testing.T) {
		assertClaims(t, Extract([]Panel{{Text: strings.Join([]string{nutrition, energy, energyValues, protein}, "\n")}}), []Claim{
			pointClaim(1, 3, energyValues, "energy", "kcal", 58000, "g", 100000),
			pointClaim(1, 3, energyValues, "energy", "kj", 241000, "g", 100000),
			pointClaim(1, 4, protein, "protein", "g", 3000, "g", 100000),
		})
	})
	t.Run("energy basis does not become panel basis", func(t *testing.T) {
		assertClaims(t, Extract([]Panel{{Text: strings.Join([]string{energy, energyValues, protein}, "\n")}}), []Claim{
			pointClaim(1, 2, energyValues, "energy", "kcal", 58000, "g", 100000),
			pointClaim(1, 2, energyValues, "energy", "kj", 241000, "g", 100000),
			reviewClaim(1, 3, protein, "protein", reasonMissing),
		})
	})
}

func TestExtractRussianMacroCannotExceedDeclaredMass(t *testing.T) {
	const heading = "Пищевая ценность на 100 г: жира -"
	const values = "200 г; белка - 3 г; углеводов - 4,2 г."
	assertClaims(t, Extract([]Panel{{Text: heading + "\n" + values}}), []Claim{
		reviewClaim(1, 2, values, "fat", reasonAmount),
		pointClaim(1, 2, values, "protein", "g", 3000, "g", 100000),
		pointClaim(1, 2, values, "carbohydrate", "g", 4200, "g", 100000),
	})
}
