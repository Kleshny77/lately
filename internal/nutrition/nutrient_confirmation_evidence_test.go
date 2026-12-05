package nutrition

import (
	"math"
	"reflect"
	"testing"

	"lately/internal/packagelabel"
)

func confirmationTestIdentity() *ProductIdentity {
	return &ProductIdentity{
		GTIN: "00036000291452",
		Variant: &ProductVariant{
			Name: "Тестовый йогурт", Brand: "Заря", PackageQuantityMilli: 130_000, PackageUnit: "g",
		},
	}
}

func confirmationTestReading(identity *ProductIdentity, panels ...packagelabel.Panel) *PackageReading {
	return &PackageReading{
		PackageReadingInput: PackageReadingInput{Identity: *identity, Panels: panels},
		Claims:              packagelabel.Extract(panels),
	}
}

func confirmationTestResult(source string, official bool, code string, milli int64, unit string) ExternalNutrientResult {
	return ExternalNutrientResult{
		Status: "found", SourceURL: source, OfficialLabel: official,
		Nutrients: []ExternalNutrientCandidate{{NutrientCode: code, Unit: unit, BasisMilli: 100_000, BasisUnit: "g", AmountMilli: milli}},
	}
}

func confirmationTestPoint(code, source, unit string, milli int64) ProductNutrientInput {
	return ProductNutrientInput{NutrientCode: code, SourceURL: source, Unit: unit, BasisUnit: "g", BasisMilli: 100_000, AmountMilli: new(milli)}
}

func TestConfirmedNutrientEvidenceKeepsIndependentExactSources(t *testing.T) {
	identity := confirmationTestIdentity()
	const labelURL = "https://example.test/label-130"
	const catalogURL = "https://fdc.nal.usda.gov/food-details/1/nutrients"
	reading := confirmationTestReading(identity, packagelabel.Panel{Side: "back", SourceURL: labelURL, Text: "На 100 г\nБелок 8 г\nЖир 0 г"},
		packagelabel.Panel{Side: "side", SourceURL: labelURL, Text: "На 50 г\nБелок 4000 мг"})
	results := []ExternalNutrientResult{
		confirmationTestResult("https://example.test/community", false, "carbohydrate", 11400, "g"),
		confirmationTestResult(catalogURL, true, "energy", 69125, "kcal"),
		confirmationTestResult(catalogURL, true, "fat", 2600, "g"),
		confirmationTestResult(catalogURL, true, "protein", 7200, "g"),
		confirmationTestResult(catalogURL, true, "iodine", 0, "ug"),
	}
	want := []ProductNutrientInput{
		confirmationTestPoint("energy", catalogURL, "kcal", 69125),
		confirmationTestPoint("fat", labelURL, "g", 0),
		confirmationTestPoint("protein", labelURL, "g", 8000),
	}
	if got := confirmedNutrientEvidence(identity, reading, results); !reflect.DeepEqual(got, want) {
		t.Fatalf("exact points = %+v, want %+v; claims = %+v", got, want, reading.Claims)
	}
	for _, other := range []*ProductIdentity{
		{GTIN: identity.GTIN, Variant: &ProductVariant{Name: "Тестовый йогурт", Brand: "Заря", PackageQuantityMilli: 260_000, PackageUnit: "g"}},
		{GTIN: "4006381333931", Variant: identity.Variant},
	} {
		if got := confirmedNutrientEvidence(other, reading, nil); len(got) != 0 {
			t.Fatalf("different variant or GTIN used label evidence: %+v", got)
		}
	}
}

func TestConfirmedNutrientEvidenceLeavesConflictingCodesUnknown(t *testing.T) {
	identity := confirmationTestIdentity()
	const labelURL = "https://example.test/label-130"
	const officialA = "https://fdc.nal.usda.gov/food-details/1/nutrients"
	const officialB = "https://fdc.nal.usda.gov/food-details/2/nutrients"
	reading := confirmationTestReading(identity,
		packagelabel.Panel{Side: "back", SourceURL: labelURL, Text: "На 100 г\nБелок 8 г\nЭнергия 17 кДж / 4 ккал"},
		packagelabel.Panel{Side: "side", SourceURL: labelURL, Text: "На 50 г\nБелок 3 г\nЖиры 0–1 г"})
	results := []ExternalNutrientResult{
		confirmationTestResult(officialA, true, "protein", 8000, "g"),
		confirmationTestResult(officialA, true, "fat", 2, "mg"),
		confirmationTestResult(officialB, true, "fat", 3, "mg"),
	}
	want := []ProductNutrientInput{confirmationTestPoint("energy", labelURL, "kcal", 4000)}
	if got := confirmedNutrientEvidence(identity, reading, results); !reflect.DeepEqual(got, want) {
		t.Fatalf("conflicting label or official value was selected: got %+v, want %+v; claims = %+v", got, want, reading.Claims)
	}
}

func TestConfirmedNutrientEvidenceUsesRangesToCheckPoints(t *testing.T) {
	identity := confirmationTestIdentity()
	const labelURL = "https://example.test/label-130"
	const catalogURL = "https://fdc.nal.usda.gov/food-details/1/nutrients"
	for _, test := range []struct {
		name, pointText string
		officialMilli   int64
		want            []ProductNutrientInput
	}{
		{"label point outside range", "\nБелок 5,2 г на 100 г", 0, nil},
		{"label point at upper bound", "\nБелок 8 г на 100 г", 0, []ProductNutrientInput{confirmationTestPoint("protein", labelURL, "g", 8000)}},
		{"official point outside range", "", 5200, nil},
		{"official point at lower bound", "", 6000, []ProductNutrientInput{confirmationTestPoint("protein", catalogURL, "g", 6000)}},
		{"range by itself", "", 0, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			reading := confirmationTestReading(identity, packagelabel.Panel{
				Side: "back", SourceURL: labelURL, Text: "На 50 г\nБелок 3000–4000 мг" + test.pointText,
			})
			var official []ExternalNutrientResult
			if test.officialMilli > 0 {
				official = append(official, confirmationTestResult(catalogURL, true, "protein", test.officialMilli, "g"))
			}
			if got := confirmedNutrientEvidence(identity, reading, official); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("range comparison = %+v, want %+v; claims = %+v", got, test.want, reading.Claims)
			}
		})
	}
}

func TestConfirmedNutrientEvidenceRespectsDeclaredServingMass(t *testing.T) {
	identity := confirmationTestIdentity()
	const labelURL = "https://example.test/label-130"
	for _, test := range []struct {
		name, text string
		known      bool
	}{
		{"inline mass", "Белок 2 г на порцию (25 г)", true},
		{"heading declares mass", "На порцию (25 г)\nБелок 2 г", true},
		{"nutrition facts serving size", "Nutrition Facts\nServing Size 1 cup (25 g)\nAmount per serving\nCalories 5\nProtein 2 g 4%", true},
		{"serving without mass", "На порцию\nБелок 2 г", false},
		{"portion heavier than package", "На порцию (200 г)\nБелок 2 г", false},
		{"unrelated serving note", "На порцию\nПример на порцию (25 г)\nБелок 2 г", false},
		{"unreadable amount", "На 100 г\nБелок 4%", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			reading := confirmationTestReading(identity, packagelabel.Panel{Side: "back", SourceURL: labelURL, Text: test.text})
			got := confirmedNutrientEvidence(identity, reading, nil)
			var protein *ProductNutrientInput
			for _, point := range got {
				if point.NutrientCode == "protein" {
					protein = &point
				}
			}
			if test.known {
				want := confirmationTestPoint("protein", labelURL, "g", 8000)
				if protein == nil || !reflect.DeepEqual(*protein, want) {
					t.Fatalf("serving did not normalize correctly: points = %+v, claims = %+v", got, reading.Claims)
				}
			} else if protein != nil {
				t.Fatalf("unsupported serving or amount became a point: %+v", protein)
			}
		})
	}
}

func TestConfirmedNutrientEvidenceDoesNotRoundConflictsOrOverflow(t *testing.T) {
	identity := confirmationTestIdentity()
	const labelURL = "https://example.test/label-130"
	reading := confirmationTestReading(identity, packagelabel.Panel{
		Side: "back", SourceURL: labelURL, Text: "Белок 0 г на 100 г\nБелок 0,001 мкг на 130 г\nЭнергия 5000000000000000 ккал на 1 г",
	})
	results := []ExternalNutrientResult{
		confirmationTestResult(labelURL, true, "energy", math.MaxInt64, "kcal"),
	}
	if got := confirmedNutrientEvidence(identity, reading, results); len(got) != 0 {
		t.Fatalf("a conflict or overflowing amount was stored: %+v", got)
	}
}
