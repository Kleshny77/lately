package nutrition

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const maxPurchasedProductCandidates = 5

var (
	ErrInvalidPurchasedProductQuery = errors.New("invalid purchased product query")
	purchasedPackageSuffix          = regexp.MustCompile(`^(?:(.*) )?([+-]?[0-9]+)(?:[,.]([0-9]+))? *(г|мл|шт|g|ml|piece|кг|л|kg|l)\.?$`)
	compoundPackageSuffix           = regexp.MustCompile(`[0-9] *[×хx*] *[0-9]+(?:[,.][0-9]+)? *(г|мл|шт|g|ml|piece|кг|л|kg|l)\.?$`)
	stockCountPackageSuffix         = regexp.MustCompile(`^(?:(.*) )?([+-]?[0-9]+)(?:[,.]([0-9]+))? *(г|мл|шт|g|ml|piece)\.?$`)
)

type PurchasedProductResolution struct {
	Status     string                      `json:"status"`
	Candidates []PurchasedProductCandidate `json:"candidates"`
	ProductID  string                      `json:"product_id,omitempty"`
	Question   string                      `json:"question,omitempty"`
	HasMore    bool                        `json:"has_more,omitempty"`
}

type PurchasedProductCandidate struct {
	Product        Product         `json:"product"`
	ReceiptName    string          `json:"receipt_name"`
	ReceiptVariant *ProductVariant `json:"receipt_variant,omitempty"`
}

func (s *Store) ResolvePurchasedProduct(ctx context.Context, account, query string) (PurchasedProductResolution, error) {
	search, err := parsePurchasedHistoryQuery(query)
	if err != nil {
		return PurchasedProductResolution{}, err
	}

	search.terms = normalizeStockWords(search.terms)

	// Use the stored receipt link as evidence and retain distinct receipt names
	// because a product can be described differently in different stores.
	rows, err := s.db.Query(ctx, `WITH evidence AS (
			SELECT DISTINCT p.id::text AS product_id, p.name AS product_name,
				p.identity AS product_identity, i.name AS receipt_name, i.identity AS receipt_identity, i.quantity_unit,
				`+receiptPackageEvidenceColumns+`
			FROM food_receipt_items i
			JOIN food_receipts r ON r.account_id = i.account_id AND r.id = i.receipt_id
			JOIN food_products p ON p.account_id = i.account_id AND p.id = i.product_id
			`+receiptBarcodeCard+`
			WHERE i.account_id = $1 AND r.purchased_at <= statement_timestamp()
		)
		SELECT * FROM evidence ORDER BY product_name, product_id,
			(receipt_identity->'variant' IS NOT NULL) DESC, receipt_name, receipt_identity`, account)
	if err != nil {
		return PurchasedProductResolution{}, err
	}
	defer rows.Close()

	result := PurchasedProductResolution{Status: "no_match", Candidates: []PurchasedProductCandidate{}}
	seen := make(map[string]struct{}, maxPurchasedProductCandidates)
	for rows.Next() {
		var candidate PurchasedProductCandidate
		var receiptIdentity *ProductIdentity
		var quantityUnit string
		var packageEvidence receiptPackageEvidence
		product := &candidate.Product
		if err := rows.Scan(&product.ID, &product.Name, &product.Identity, &candidate.ReceiptName, &receiptIdentity, &quantityUnit,
			&packageEvidence.barcodeCardID, &packageEvidence.barcodeIdentity, &packageEvidence.labelVariants); err != nil {
			return PurchasedProductResolution{}, err
		}
		stock := stockProductEvidence{product: *product, lotName: candidate.ReceiptName, receiptIdentity: receiptIdentity}
		if receiptLotConflict(stock, packageEvidence, quantityUnit) {
			continue
		}
		receiptVariant := productVariant(receiptIdentity)
		if _, matched := seen[product.ID]; matched || !search.matches(stock, quantityUnit) {
			continue
		}
		if len(result.Candidates) == maxPurchasedProductCandidates {
			result.HasMore = true
			break
		}
		seen[product.ID] = struct{}{}
		if productVariant(product.Identity) == nil {
			candidate.ReceiptVariant = receiptVariant
		}
		result.Candidates = append(result.Candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PurchasedProductResolution{}, err
	}

	switch len(result.Candidates) {
	case 0:
	case 1:
		result.Status = "matched"
		result.ProductID = result.Candidates[0].Product.ID
	default:
		result.Status = "ambiguous"
		result.Question = "Какой вариант записать?"
	}
	return result, nil
}

type purchasedProductQuery struct {
	terms                []string
	packageQuantityMilli int64
	packageUnit          string
}

func parsePurchasedProductQuery(query string) (purchasedProductQuery, error) {
	return parsePurchasedProductText(query, purchasedPackageSuffix, true)
}

func parseStockCountName(name string) (purchasedProductQuery, error) {
	// Changes to search syntax must preserve the interpretation of saved count names.
	return parsePurchasedProductText(name, stockCountPackageSuffix, false)
}

func parsePurchasedProductText(query string, packageSuffix *regexp.Regexp, allowSentencePunctuation bool) (purchasedProductQuery, error) {
	if !validProductName(query) {
		return purchasedProductQuery{}, ErrInvalidPurchasedProductQuery
	}

	search := purchasedProductQuery{}
	normalized := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	if allowSentencePunctuation {
		normalized = strings.TrimSpace(strings.TrimRight(normalized, "?!"))
		// These expressions describe a multipack, not a single package size.
		if compoundPackageSuffix.MatchString(normalized) {
			return purchasedProductQuery{}, ErrInvalidPurchasedProductQuery
		}
	}
	if suffix := packageSuffix.FindStringSubmatch(normalized); suffix != nil {
		// Kilograms/litres contain a thousand base units, each stored in thousandths.
		scale := 3
		switch suffix[4] {
		case "кг", "kg", "л", "l":
			scale = 6
		}
		fraction := strings.TrimRight(suffix[3], "0")
		if len(fraction) > scale {
			return purchasedProductQuery{}, ErrInvalidPurchasedProductQuery
		}
		// Convert the decimal to the stored scale without rounding or using a float.
		milli, err := strconv.ParseInt(suffix[2]+fraction+strings.Repeat("0", scale-len(fraction)), 10, 64)
		if err != nil || milli <= 0 {
			return purchasedProductQuery{}, ErrInvalidPurchasedProductQuery
		}
		query = suffix[1]
		search.packageQuantityMilli = milli
		search.packageUnit = suffix[4]
		switch search.packageUnit {
		case "г", "кг", "kg":
			search.packageUnit = "g"
		case "мл", "л", "l":
			search.packageUnit = "ml"
		case "шт":
			search.packageUnit = "piece"
		}
	}

	terms := productWords(query)
	if len(terms) >= 2 {
		prefix := terms[0] + " " + terms[1]
		switch prefix {
		case "мой обычный", "моя обычная", "мое обычное", "мои обычные":
			terms = terms[2:]
		}
	}
	if len(terms) == 0 {
		return purchasedProductQuery{}, ErrInvalidPurchasedProductQuery
	}
	search.terms = terms
	return search, nil
}

func productWords(text string) []string {
	// Fold in Go for consistent matching on databases with different collations.
	text = strings.ReplaceAll(strings.ToLower(text), "ё", "е")
	return strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

func productVariant(identity *ProductIdentity) *ProductVariant {
	if identity == nil {
		return nil
	}
	return identity.Variant
}

func (q purchasedProductQuery) matches(product Product, receiptName string, receiptVariant *ProductVariant) bool {
	cardVariant := productVariant(product.Identity)
	// A stockkeeping size needs structured evidence from this card or its
	// supporting receipt line. Words from another line cannot supply its size.
	if q.packageUnit != "" {
		if (cardVariant == nil && receiptVariant == nil) ||
			!q.compatiblePackage(cardVariant) || !q.compatiblePackage(receiptVariant) {
			return false
		}
	}
	if receiptVariant == nil && cardVariant != nil {
		receiptName += " " + cardVariant.Brand
	}
	return containsProductWords(q.terms, withProductVariant(product.Name, cardVariant)) ||
		containsProductWords(q.terms, withProductVariant(receiptName, receiptVariant))
}

func (q purchasedProductQuery) compatiblePackage(variant *ProductVariant) bool {
	return variant == nil ||
		variant.PackageQuantityMilli == q.packageQuantityMilli && variant.PackageUnit == q.packageUnit
}

func withProductVariant(name string, variant *ProductVariant) string {
	if variant == nil {
		return name
	}
	return strings.Join([]string{name, variant.Brand, variant.Name}, " ")
}

func containsProductWords(terms []string, evidence string) bool {
	words := productWords(evidence)
	match := make(map[string]struct{}, len(words))
	for _, word := range words {
		match[word] = struct{}{}
	}
	for _, term := range terms {
		if _, present := match[term]; !present {
			return false
		}
	}
	return true
}
