package nutrition

import "slices"

// The marker cannot appear in tokenized product text. It describes a name or
// variant label for matching only and carries no evidence about nutrition.
const sugarFreeStockLabel = "\x00sugar_free"

func compactStockTextMatches(terms []string, name string, variant *ProductVariant, fallbackBrand string) bool {
	query := stockSugarLabelTerms(terms, true)
	if !slices.Contains(terms, "энергетик") || !slices.Contains(query, sugarFreeStockLabel) {
		return containsStockTerms(terms, normalizeStockWords(productWords(withProductVariant(name+" "+fallbackBrand, variant))))
	}

	nameWords, variantWords, brandWords := compactStockLabelWords(name, variant, fallbackBrand)
	if !energyDrinkLabel(nameWords, variantWords) {
		return false
	}
	if contradictsSugarFreeLabel(nameWords) || contradictsSugarFreeLabel(variantWords) {
		return false
	}
	nameWords, variantWords, allowShorthand := guardedStockLabelWords(nameWords, variantWords, brandWords)
	evidence := append(stockSugarLabelTerms(nameWords, allowShorthand),
		stockSugarLabelTerms(variantWords, allowShorthand)...)
	return containsStockTerms(query, append(evidence, brandWords...))
}

func compactStockLabelWords(name string, variant *ProductVariant, fallbackBrand string) (nameWords, variantWords, brandWords []string) {
	nameWords = stockLabelNameWords(name)
	if variant != nil {
		variantWords = stockLabelNameWords(variant.Name)
		brandWords = productWords(variant.Brand)
	} else {
		brandWords = productWords(fallbackBrand)
	}
	return
}

func energyDrinkLabel(nameWords, variantWords []string) bool {
	return slices.Contains(nameWords, "энергетик") || slices.Contains(variantWords, "энергетик")
}

func guardedStockLabelWords(nameWords, variantWords, brandWords []string) ([]string, []string, bool) {
	// The brand contributes ordinary search words only. When the brand itself
	// uses zero, a bare instance in a display name cannot establish the label.
	allowShorthand := !hasZeroLabelWord(brandWords) && !hasCaffeineWord(nameWords) && !hasCaffeineWord(variantWords)
	if slices.Contains(stockSugarLabelTerms(brandWords, false), sugarFreeStockLabel) {
		nameWords = removeStockBrandPhrase(nameWords, brandWords)
		variantWords = removeStockBrandPhrase(variantWords, brandWords)
	}
	return nameWords, variantWords, allowShorthand
}

func compactStockSugarConflictWithinSource(name string, variant *ProductVariant) bool {
	if variant == nil {
		return false
	}
	nameWords, variantWords, brandWords := compactStockLabelWords(name, variant, "")
	if !energyDrinkLabel(nameWords, variantWords) {
		return false
	}
	nameWords, variantWords, allowShorthand := guardedStockLabelWords(nameWords, variantWords, brandWords)
	nameFree := slices.Contains(stockSugarLabelTerms(nameWords, allowShorthand), sugarFreeStockLabel)
	variantFree := slices.Contains(stockSugarLabelTerms(variantWords, allowShorthand), sugarFreeStockLabel)
	return nameFree && explicitlyContainsSugar(variantWords) || variantFree && explicitlyContainsSugar(nameWords)
}

func stockLabelNameWords(name string) []string {
	// Ignore a metric suffix for label matching only. The package size itself
	// still needs structured evidence; saved physical count names keep their parser.
	if parsed, err := parsePurchasedProductText(name, purchasedPackageSuffix, false); err == nil && parsed.packageUnit != "" {
		return normalizeStockWords(parsed.terms)
	}
	return normalizeStockWords(productWords(name))
}

func removeStockBrandPhrase(words, brand []string) []string {
	for i := 0; i+len(brand) <= len(words); i++ {
		if slices.Equal(words[i:i+len(brand)], brand) {
			return append(slices.Clone(words[:i]), words[i+len(brand):]...)
		}
	}
	return words
}

// Opposing explicit labels within or across sources prevent the lot from
// being proposed as a verified variant for any query.
func compactStockSugarConflict(evidence stockProductEvidence) bool {
	card, receipt := productVariant(evidence.product.Identity), productVariant(evidence.receiptIdentity)
	if compactStockSugarConflictWithinSource(evidence.product.Name, card) || compactStockSugarConflictWithinSource(evidence.lotName, receipt) {
		return true
	}
	terms := []string{"энергетик", "без", "сахара"}
	cardFree := compactStockTextMatches(terms, evidence.product.Name, card, "")
	var receiptBrand string
	if receipt == nil && card != nil {
		receiptBrand = card.Brand
	}
	receiptFree := compactStockTextMatches(terms, evidence.lotName, receipt, receiptBrand)
	return cardFree && explicitlyContainsSugar(productWords(withProductVariantName(evidence.lotName, receipt))) ||
		receiptFree && explicitlyContainsSugar(productWords(withProductVariantName(evidence.product.Name, card)))
}

func explicitlyContainsSugar(words []string) bool {
	for i := 1; i < len(words); i++ {
		if words[i-1] == "с" && words[i] == "сахаром" ||
			words[i-1] == "with" && words[i] == "sugar" {
			return true
		}
	}
	return false
}
func hasZeroLabelWord(words []string) bool {
	return slices.Contains(words, "zero") || slices.Contains(words, "зеро")
}

func hasCaffeineWord(words []string) bool {
	for _, word := range words {
		switch word {
		case "caffeine", "кофеин", "кофеина", "кофеином":
			return true
		}
	}
	return false
}
func contradictsSugarFreeLabel(words []string) bool {
	if slices.Contains(words, "не") || slices.Contains(words, "not") {
		return true
	}
	return explicitlyContainsSugar(words)
}

func stockSugarLabelTerms(words []string, allowShorthand bool) []string {
	if contradictsSugarFreeLabel(words) {
		return words
	}
	for i := 1; i < len(words); i++ {
		switch {
		case words[i-1] == "без" && words[i] == "сахара",
			(words[i-1] == "zero" || words[i-1] == "зеро") && (words[i] == "sugar" || words[i] == "сахара"),
			words[i-1] == "sugar" && words[i] == "free":
			return replaceStockSugarLabel(words, i-1, i+1)
		}
	}
	if allowShorthand && len(words) > 0 && (words[len(words)-1] == "zero" || words[len(words)-1] == "зеро") {
		if hasCaffeineWord(words) {
			return words
		}
		return replaceStockSugarLabel(words, len(words)-1, len(words))
	}
	return words
}

func replaceStockSugarLabel(words []string, start, end int) []string {
	result := make([]string, 0, len(words)-(end-start)+1)
	result = append(result, words[:start]...)
	result = append(result, sugarFreeStockLabel)
	return append(result, words[end:]...)
}

func withProductVariantName(name string, variant *ProductVariant) string {
	if variant == nil {
		return name
	}
	return name + " " + variant.Name
}
