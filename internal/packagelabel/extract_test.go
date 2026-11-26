package packagelabel

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestExtractPreservesPrintedValuesAndEvidence(t *testing.T) {
	panels := []Panel{
		{Side: "front", SourceURL: "https://example.test/front", Text: "Мой продукт\r\n  Содержит йод: 25 мкг на 100 г\r\nКлетчатка 2,8 г"},
		{Side: "back", SourceURL: "https://example.test/back", Text: strings.Join([]string{
			"Пищевая ценность на 100 г продукта",
			"Энергетическая ценность: 420 кДж / 100 ккал",
			"Белки, г: 4,2",
			"Углеводы: 5–6 г",
			"Из них сахара: 0 г",
			"Vitamin B12 0.125 µg",
			"Sodium 1,234 mg",
		}, "\n")},
	}
	got := Extract(panels)
	want := []Claim{
		pointClaim(1, 2, "  Содержит йод: 25 мкг на 100 г", "iodine", "ug", 25000, "g", 100000),
		reviewClaim(1, 3, "Клетчатка 2,8 г", "fiber", reasonMissing),
		pointClaim(2, 2, "Энергетическая ценность: 420 кДж / 100 ккал", "energy", "kj", 420000, "g", 100000),
		pointClaim(2, 2, "Энергетическая ценность: 420 кДж / 100 ккал", "energy", "kcal", 100000, "g", 100000),
		pointClaim(2, 3, "Белки, г: 4,2", "protein", "g", 4200, "g", 100000),
		{
			PanelIndex: 2, LineNumber: 4, Quote: "Углеводы: 5–6 г", NutrientCode: "carbohydrate", Status: statusExtracted,
			Unit: "g", MinMilli: new(int64(5000)), MaxMilli: new(int64(6000)), BasisUnit: "g", BasisMilli: new(int64(100000)),
		},
		pointClaim(2, 5, "Из них сахара: 0 г", "sugar", "g", 0, "g", 100000),
		pointClaim(2, 6, "Vitamin B12 0.125 µg", "vitamin_b12", "ug", 125, "g", 100000),
		reviewClaim(2, 7, "Sodium 1,234 mg", "sodium", reasonAmount),
	}
	assertClaims(t, got, want)
}

func TestExtractUsesBasisOnlyWithinItsScope(t *testing.T) {
	panels := []Panel{
		{Text: strings.Join([]string{
			"Vitamin C 12 mg",
			"",
			"Nutrition per 100 g",
			"Protein 4.2 g",
			"Ingredients: rolled oats, 5 g sugar",
			"Sodium 42 mg",
			"In 100 g water, add a pinch of salt",
			"Salt 0.3 g",
		}, "\n")},
		{Text: strings.Join([]string{
			"Fibre 2.8 g",
			"Nutrition Facts: per 100 g | per serving (30 g)",
			"Total Fat 6 g",
			"Contains fibre: 2.8 g per 100 g",
			"Iron (per serving) 3 mg",
			"",
			"Amount per package",
			"Vitamin C (mg) 25",
		}, "\n")},
		{Text: "Per 100 ml\nEnergy (kJ/kcal) 420/100\nProtein 1.25 g"},
		{Text: "На 1 шт.\nКальций 15 мг\nЖелезо: 2 мг / 100 мл"},
	}
	want := []Claim{
		reviewClaim(1, 1, "Vitamin C 12 mg", "vitamin_c", reasonMissing),
		pointClaim(1, 4, "Protein 4.2 g", "protein", "g", 4200, "g", 100000),
		reviewClaim(1, 6, "Sodium 42 mg", "sodium", reasonMissing),
		reviewClaim(1, 8, "Salt 0.3 g", "salt", reasonAmbiguous),
		reviewClaim(2, 1, "Fibre 2.8 g", "fiber", reasonMissing),
		reviewClaim(2, 3, "Total Fat 6 g", "fat", reasonAmbiguous),
		pointClaim(2, 4, "Contains fibre: 2.8 g per 100 g", "fiber", "g", 2800, "g", 100000),
		pointClaim(2, 5, "Iron (per serving) 3 mg", "iron", "mg", 3000, "serving", 1000),
		pointClaim(2, 8, "Vitamin C (mg) 25", "vitamin_c", "mg", 25000, "package", 1000),
		pointClaim(3, 2, "Energy (kJ/kcal) 420/100", "energy", "kj", 420000, "ml", 100000),
		pointClaim(3, 2, "Energy (kJ/kcal) 420/100", "energy", "kcal", 100000, "ml", 100000),
		pointClaim(3, 3, "Protein 1.25 g", "protein", "g", 1250, "ml", 100000),
		pointClaim(4, 2, "Кальций 15 мг", "calcium", "mg", 15000, "piece", 1000),
		pointClaim(4, 3, "Железо: 2 мг / 100 мл", "iron", "mg", 2000, "ml", 100000),
	}
	assertClaims(t, Extract(panels), want)
}

func TestExtractReviewNeverInventsAnAmount(t *testing.T) {
	lines := []struct{ line, nutrient string }{
		{"Protein 4.O g", "protein"},
		{"Protein <5 g", "protein"},
		{"Protein -5 g", "protein"},
		{"Protein 4000 calories", "protein"},
		{"Sodium at least 4 mg", "sodium"},
		{"Sodium 34 mg per 100 g (15% Daily Value)", "sodium"},
		{"Salt 1 234 mg", "salt"},
		{"Fibre 6–4 g", "fiber"},
		{"Fibre 1mg to 2g", "fiber"},
		{"Vitamin C (mg) 4 g", "vitamin_c"},
		{"Energy 220 kJ / 100 kJ", "energy"},
		{"Iodine 12", "iodine"},
		{"Iodine 9223372036854776 mg", "iodine"},
		{"Iodine 0.0045 mg", "iodine"},
	}
	text := []string{"Per 100 g"}
	var want []Claim
	for i, item := range lines {
		text = append(text, item.line)
		want = append(want, reviewClaim(1, i+2, item.line, item.nutrient, reasonAmount))
	}
	text = append(text, "Iron 12 mg per 100 oz", "Salted peanuts", "Contains trace amounts of vitamin C")
	want = append(want, reviewClaim(1, len(lines)+2, "Iron 12 mg per 100 oz", "iron", reasonAmbiguous))
	assertClaims(t, Extract([]Panel{{Text: strings.Join(text, "\n")}}), want)
}

func TestExtractReturnsEmptyArray(t *testing.T) {
	got, err := json.Marshal(Extract([]Panel{{Text: "Ingredients: salt, iron"}}))
	if err != nil || string(got) != "[]" {
		t.Fatalf("empty claims = %s, %v", got, err)
	}
}

func TestExtractRejectsIncompleteOrMulticolumnBasisDeclarations(t *testing.T) {
	for _, heading := range []string{
		"Nutrition per 100 g to 150 g",
		"Nutrition per 100 g | 1 serving",
		"Nutrition per 100 g | 100 ml | 1 serving",
		"Nutrition per 100 g with an unspecified qualifier",
		"Per cup",
		"Per",
		"На:",
	} {
		t.Run(heading, func(t *testing.T) {
			got := Extract([]Panel{{Text: "Nutrition per 100 g\n" + heading + "\nProtein 4 g"}})
			assertClaims(t, got, []Claim{reviewClaim(1, 3, "Protein 4 g", "protein", reasonAmbiguous)})
		})
	}
	for _, test := range []struct {
		heading, unit string
		milli         int64
	}{
		{"Nutrition per 100 g of product:", "g", 100000},
		{"Nutrition per 100 ml products", "ml", 100000},
		{"Nutrition Facts (per serving (30 g))", "serving", 1000},
	} {
		t.Run(test.heading, func(t *testing.T) {
			got := Extract([]Panel{{Text: test.heading + "\nProtein 4 g"}})
			assertClaims(t, got, []Claim{pointClaim(1, 2, "Protein 4 g", "protein", "g", 4000, test.unit, test.milli)})
		})
	}
}

func TestExtractDoesNotInheritBasisAcrossUnresolvedHeadings(t *testing.T) {
	for _, test := range []struct {
		heading, newHeading, protein, fiber, reason string
	}{
		{"На 100 г", "В одной порции", "Белки 4 г", "Клетчатка 2 г", reasonAmbiguous},
		{"На 100 г", "В том числе на 1 порцию:", "Белки 4 г", "Клетчатка 2 г", reasonAmbiguous},
		{"На 100 г", "В том числе: (на 1 порцию)", "Белки 4 г", "Клетчатка 2 г", reasonAmbiguous},
		{"На 100 г", "В том числе — Пищевая ценность на 1 порцию", "Белки 4 г", "Клетчатка 2 г", reasonAmbiguous},
		{"Nutrition per 100 g", "In 100 ml | 1 serving", "Protein 4 g", "Fibre 2 g", reasonAmbiguous},
		{"Nutrition per 100 g", "Nutrition facts", "Protein 4 g", "Fibre 2 g", reasonMissing},
		{"Nutrition per 100 g", "Nutrition Facts—per serving", "Protein 4 g", "Fibre 2 g", reasonAmbiguous},
		{"Nutrition per 100 g", "Nutrition Facts/per cup", "Protein 4 g", "Fibre 2 g", reasonAmbiguous},
		{"Nutrition per 100 g", "Nutrition Facts|", "Protein 4 g", "Fibre 2 g", reasonMissing},
	} {
		t.Run(test.newHeading, func(t *testing.T) {
			got := Extract([]Panel{{Text: strings.Join([]string{test.heading, test.protein, test.newHeading, test.fiber}, "\n")}})
			assertClaims(t, got, []Claim{
				pointClaim(1, 2, test.protein, "protein", "g", 4000, "g", 100000),
				reviewClaim(1, 4, test.fiber, "fiber", test.reason),
			})
		})
	}
}

func TestExtractIodizedSaltToleranceWithPrintedBasis(t *testing.T) {
	const quote = "Содержание йода в соли (40±15) мкг/г."
	const zeroMinimum = "Йод: ( 0,5 ± 0,5 ) мкг / 1 г"
	got := Extract([]Panel{
		{Text: "Йодированная соль"},
		{Text: quote + "\r\n" + zeroMinimum},
	})
	assertClaims(t, got, []Claim{
		rangeClaim(2, 1, quote, "iodine", "ug", 25_000, 55_000, "g", 1_000),
		rangeClaim(2, 2, zeroMinimum, "iodine", "ug", 0, 1_000, "g", 1_000),
	})
}

func TestExtractDoesNotGuessMalformedToleranceOrBasis(t *testing.T) {
	for _, test := range []struct {
		line, reason string
	}{
		{"Содержание йода в соли (5±10) мкг/г.", reasonAmount},
		{"Содержание йода в соли (9223372036854775±1) мкг/г.", reasonAmount},
		{"Содержание йода в соли (40±) мкг/г.", reasonAmount},
		{"Содержание йода в соли (40±-15) мкг/г.", reasonAmount},
		{"Содержание йода в соли (40 мкг±15 мг)/г.", reasonAmount},
		{"Содержание йода в соли 40±15 мкг/г.", reasonAmount},
		{"Содержание йода в соли (40±15) мкг/.", reasonAmount},
		{"Содержание йода в соли (40±15) мкг/г/мл", reasonAmount},
		{"Содержание йода в соли (40±15) мкг/г продукта", reasonAmount},
		{"Содержание йода в соли (40±15) мкг", reasonMissing},
	} {
		t.Run(test.line, func(t *testing.T) {
			assertClaims(t, Extract([]Panel{{Text: test.line}}), []Claim{reviewClaim(1, 1, test.line, "iodine", test.reason)})
		})
	}
}

func TestExtractSucroseAndEnergyFromCondensedMilk(t *testing.T) {
	lines := []string{
		"Пищевая ценность на 100 г продукта",
		"Белки 8,0 г",
		"Жиры 8,5 г",
		"Углеводы 56,0 г",
		"В том числе сахарозы 43,5 г",
		"Энергетическая ценность 330 ккал",
		"В том числе: сахара 5 г",
		"В том числе неразмеченное вещество 1 г на порцию",
		"Энергетическая ценность: 1380 кДж / 330 ккал",
	}
	assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), []Claim{
		pointClaim(1, 2, lines[1], "protein", "g", 8_000, "g", 100_000),
		pointClaim(1, 3, lines[2], "fat", "g", 8_500, "g", 100_000),
		pointClaim(1, 4, lines[3], "carbohydrate", "g", 56_000, "g", 100_000),
		pointClaim(1, 5, lines[4], "sucrose", "g", 43_500, "g", 100_000),
		pointClaim(1, 6, lines[5], "energy", "kcal", 330_000, "g", 100_000),
		pointClaim(1, 7, lines[6], "sugar", "g", 5_000, "g", 100_000),
		pointClaim(1, 9, lines[8], "energy", "kj", 1_380_000, "g", 100_000),
		pointClaim(1, 9, lines[8], "energy", "kcal", 330_000, "g", 100_000),
	})
}

func TestExtractSubordinateServingHeadingLeavesEnergyAmbiguous(t *testing.T) {
	const energy = "Энергетическая ценность 120 ккал"
	assertClaims(t, Extract([]Panel{{Text: "На 100 г\nВ том числе на 1 порцию:\n" + energy}}),
		[]Claim{reviewClaim(1, 3, energy, "energy", reasonAmbiguous)})
}

func TestExtractSubordinateHeadingWithValuesDoesNotCarryBasis(t *testing.T) {
	const protein = "Белки 4 г"
	for _, heading := range []string{
		"В том числе значения на 1 порцию:",
		"В том числе значения на 1 порцию",
	} {
		t.Run(heading, func(t *testing.T) {
			assertClaims(t, Extract([]Panel{{Text: "На 100 г\n" + heading + "\n" + protein}}),
				[]Claim{reviewClaim(1, 3, protein, "protein", reasonAmbiguous)})
		})
	}
	assertClaims(t, Extract([]Panel{{Text: "На 100 г\nВ том числе неразмеченное вещество 1 г на порцию\n" + protein}}),
		[]Claim{pointClaim(1, 3, protein, "protein", "g", 4000, "g", 100000)})
}

func TestExtractSubordinateRowDoesNotEstablishBasis(t *testing.T) {
	lines := []string{
		"В том числе сахарозы 43,5 г на 100 г",
		"Энергетическая ценность 330 ккал",
	}
	assertClaims(t, Extract([]Panel{{Text: strings.Join(lines, "\n")}}), []Claim{
		pointClaim(1, 1, lines[0], "sucrose", "g", 43_500, "g", 100_000),
		reviewClaim(1, 2, lines[1], "energy", reasonMissing),
	})
}

func rangeClaim(panel, line int, quote, nutrient, unit string, min, max int64, basisUnit string, basis int64) Claim {
	return Claim{
		PanelIndex: panel, LineNumber: line, Quote: quote, NutrientCode: nutrient, Status: statusExtracted,
		Unit: unit, MinMilli: new(min), MaxMilli: new(max), BasisMilli: new(basis), BasisUnit: basisUnit,
	}
}

func pointClaim(panel, line int, quote, nutrient, unit string, amount int64, basisUnit string, basis int64) Claim {
	return Claim{
		PanelIndex: panel, LineNumber: line, Quote: quote, NutrientCode: nutrient, Status: statusExtracted,
		Unit: unit, AmountMilli: new(amount), BasisMilli: new(basis), BasisUnit: basisUnit,
	}
}

func reviewClaim(panel, line int, quote, nutrient, reason string) Claim {
	return Claim{PanelIndex: panel, LineNumber: line, Quote: quote, NutrientCode: nutrient, Status: statusNeedsReview, Reason: reason}
}

func assertClaims(t *testing.T, got, want []Claim) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("claims:\n%s\nwant:\n%s", gotJSON, wantJSON)
	}
}
