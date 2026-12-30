package nutrition

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

var (
	explicitSetSuffix = regexp.MustCompile(`^(.+) ([0-9]+) *[×хx*] *([0-9]+(?:[,.][0-9]+)? *(?:г|мл|g|ml|кг|л|kg|l)\.?)$`)
	setMultiplier     = regexp.MustCompile(`[0-9] *[×хx*] *[+-]?[0-9]`)
)

type purchasedHistoryQuery struct {
	purchasedProductQuery
	setCount       int64
	setSingleMilli int64
}

// The explicit set syntax belongs to receipt history. Availability and saved
// stock counts continue to use their existing parsers.
func parsePurchasedHistoryQuery(query string) (purchasedHistoryQuery, error) {
	if !validProductName(query) {
		return purchasedHistoryQuery{}, ErrInvalidPurchasedProductQuery
	}
	normalized := strings.TrimSpace(strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(query)), " "), "?!"))
	if compoundPackageSuffix.MatchString(normalized) ||
		slices.Contains(productWords(normalized), "набор") && setMultiplier.MatchString(normalized) {
		return parsePurchasedSet(normalized)
	}
	single, err := parsePurchasedProductQuery(query)
	return purchasedHistoryQuery{purchasedProductQuery: single}, err
}

func parsePurchasedSet(normalized string) (purchasedHistoryQuery, error) {
	match := explicitSetSuffix.FindStringSubmatch(normalized)
	if match == nil || setMultiplier.MatchString(match[1]) {
		return purchasedHistoryQuery{}, ErrInvalidPurchasedProductQuery
	}
	count, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil || count < 2 {
		return purchasedHistoryQuery{}, ErrInvalidPurchasedProductQuery
	}
	single, err := parsePurchasedProductQuery(match[1] + " " + match[3])
	if err != nil || !slices.Contains(single.terms, "набор") || single.packageQuantityMilli <= 0 ||
		single.packageQuantityMilli > math.MaxInt64/count {
		return purchasedHistoryQuery{}, ErrInvalidPurchasedProductQuery
	}
	single.terms = slices.DeleteFunc(single.terms, func(word string) bool { return word == "набор" })
	if !slices.ContainsFunc(single.terms, func(word string) bool {
		return strings.ContainsFunc(word, unicode.IsLetter)
	}) {
		return purchasedHistoryQuery{}, ErrInvalidPurchasedProductQuery
	}
	size := single.packageQuantityMilli
	single.packageQuantityMilli *= count
	return purchasedHistoryQuery{purchasedProductQuery: single, setCount: count, setSingleMilli: size}, nil
}

func (q purchasedHistoryQuery) matches(stock stockProductEvidence, receiptUnit string) bool {
	if q.setCount == 0 {
		return compactStockMatches(q.purchasedProductQuery, stock)
	}
	receipt := productVariant(stock.receiptIdentity)
	card := productVariant(stock.product.Identity)
	if receiptUnit != "piece" || receipt == nil || !q.compatiblePackage(receipt) || !q.compatiblePackage(card) {
		return false
	}
	line, err := parsePurchasedSet(strings.Join(strings.Fields(strings.ToLower(stock.lotName)), " "))
	if err != nil || line.setCount != q.setCount || line.setSingleMilli != q.setSingleMilli || line.packageUnit != q.packageUnit {
		return false
	}

	// All positive text evidence comes from this same receipt name, excluding
	// the multiplier and the set marker. Card or variant text cannot supply it.
	words := normalizeStockWords(line.terms)
	// The set suffix would hide the terminal Zero label from the ordinary
	// conflict check. Strip it for that check even on an unqualified query.
	stock.lotName = strings.Join(words, " ")
	if compactStockSugarConflict(stock) {
		return false
	}
	terms := q.terms
	if slices.Contains(terms, "энергетик") {
		terms = stockSugarLabelTerms(terms, true)
	}
	if stock.product.ID != "" {
		// A receipt may match the query yet point to an unrelated card.
		// Require the same ordinary search terms on the linked card without
		// using its sugar label as positive evidence for the receipt name.
		cardTerms := slices.DeleteFunc(slices.Clone(terms), func(word string) bool { return word == sugarFreeStockLabel })
		cardWords := normalizeStockWords(productWords(withProductVariant(stock.product.Name, card)))
		if !containsStockTerms(cardTerms, cardWords) {
			return false
		}
	}
	if slices.Contains(terms, sugarFreeStockLabel) {
		if contradictsSugarFreeLabel(words) || contradictsSugarFreeLabel(productWords(withProductVariantName(stock.product.Name, card))) ||
			contradictsSugarFreeLabel(productWords(receipt.Name)) {
			return false
		}
		words, _, allowShorthand := guardedStockLabelWords(words, stockLabelNameWords(receipt.Name), productWords(receipt.Brand))
		var cardWords, cardBrand []string
		if card != nil {
			cardWords = stockLabelNameWords(card.Name)
			cardBrand = productWords(card.Brand)
		}
		words, _, allowCardShorthand := guardedStockLabelWords(words, cardWords, cardBrand)
		allowShorthand = allowShorthand && allowCardShorthand && !hasCaffeineWord(stockLabelNameWords(stock.product.Name))
		words = stockSugarLabelTerms(words, allowShorthand)
		return containsStockTerms(terms, words)
	}
	return containsStockTerms(terms, words)
}
