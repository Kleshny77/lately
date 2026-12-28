package nutrition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	DefaultCurrentInventoryLimit = 15
	MaxCurrentInventoryLimit     = 30
	MaxCurrentInventoryOffset    = 1000000
)

type CurrentInventoryRequest struct {
	Mode             string
	Query            string
	Limit            int
	Offset           int
	ExpectedRevision string
}

type CurrentInventorySnapshot struct {
	Mode                 string                       `json:"mode,omitempty"`
	ReviewItems          []CurrentInventoryReviewItem `json:"review_items,omitempty"`
	Revision             string                       `json:"revision"`
	Status               string                       `json:"status"`
	AsOf                 string                       `json:"as_of"`
	Items                []CurrentInventoryItem       `json:"items"`
	HasMore              bool                         `json:"has_more"`
	NextOffset           *int                         `json:"next_offset,omitempty"`
	NeedsCheck           bool                         `json:"needs_check"`
	CheckReasons         []string                     `json:"check_reasons,omitempty"`
	LotSelectionRequired bool                         `json:"lot_selection_required,omitempty"`
}

type CurrentInventoryItem struct {
	CurrentStockLot
	ProductID            string    `json:"product_id,omitempty"`
	Name                 string    `json:"name"`
	ReceiptName          string    `json:"receipt_name,omitempty"`
	Brand                string    `json:"brand,omitempty"`
	Variant              string    `json:"variant,omitempty"`
	PackageQuantityMilli string    `json:"package_quantity_milli,omitempty"`
	PackageUnit          string    `json:"package_unit,omitempty"`
	Status               string    `json:"status"`
	IdentityStatus       string    `json:"identity_status"`
	BundleParentLotID    *string   `json:"bundle_parent_lot_id,omitempty"`
	Source               string    `json:"source"`
	PurchasedAt          time.Time `json:"purchased_at"`
	ObservedAt           time.Time `json:"observed_at"`
}

// Review rows identify evidence to check, not stock available for consumption.
// QuantityMilli is the original measured count, present only for observations.
type CurrentInventoryReviewItem struct {
	Reason            string    `json:"reason"`
	Source            string    `json:"source"`
	Name              string    `json:"name"`
	CountID           string    `json:"count_id,omitempty"`
	LotID             string    `json:"lot_id,omitempty"`
	BundleParentLotID *string   `json:"bundle_parent_lot_id,omitempty"`
	QuantityMilli     string    `json:"quantity_milli,omitempty"`
	QuantityUnit      string    `json:"quantity_unit"`
	ObservedAt        time.Time `json:"observed_at"`
}

const compactStockLotsQuery = `SELECT ` + currentStockLotColumns + `, l.receipt_id IS NOT NULL, l.bundle_parent_lot_id::text
` + currentStockLotSources + `
ORDER BY l.received_at DESC, l.id`

type compactStockDecision struct {
	Item      CurrentInventoryItem
	Reason    string
	Available bool
}

type inventoryPage struct {
	items       []CurrentInventoryItem
	reviewItems []CurrentInventoryReviewItem
	matches     int
	variants    map[string]bool
	reasons     map[string]bool
}

func (s *Store) ReadCurrentInventory(ctx context.Context, account string, input CurrentInventoryRequest) (CurrentInventorySnapshot, error) {
	if input.Mode != "" && input.Mode != "available" && input.Mode != "review" {
		return CurrentInventorySnapshot{}, InvalidStockInput{Field: "mode"}
	}
	if input.Limit == 0 {
		input.Limit = DefaultCurrentInventoryLimit
	}
	if input.Limit < 1 || input.Limit > MaxCurrentInventoryLimit {
		return CurrentInventorySnapshot{}, InvalidStockInput{Field: "limit"}
	}
	if input.Offset < 0 || input.Offset > MaxCurrentInventoryOffset {
		return CurrentInventorySnapshot{}, InvalidStockInput{Field: "offset"}
	}
	query := strings.TrimSpace(input.Query)
	var search purchasedProductQuery
	if query != "" {
		var err error
		search, err = parsePurchasedProductQuery(query)
		if err != nil {
			return CurrentInventorySnapshot{}, err
		}
		search.terms = normalizeStockWords(search.terms)
	}

	result := CurrentInventorySnapshot{AsOf: s.inventoryDay(time.Now()), Items: []CurrentInventoryItem{}}
	if input.Mode == "review" {
		result.Mode = input.Mode
	}
	page := inventoryPage{items: result.Items, variants: make(map[string]bool), reasons: make(map[string]bool)}
	revision := sha256.New()
	encode := json.NewEncoder(revision)
	if err := encode.Encode([2]string{"compact-stock-v2", result.AsOf}); err != nil {
		return CurrentInventorySnapshot{}, err
	}
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
		if err != nil {
			return err
		}
		for i := range counts {
			evidence := &counts[i]
			evidence.query.terms = normalizeStockWords(evidence.query.terms)
			if err := encode.Encode(evidence.count); err != nil {
				return err
			}
			if !compactStockCountMatches(search, *evidence) {
				continue
			}
			count := evidence.count
			reason := "count_observation"
			if count.QuantityMilli > 0 {
				reason = "unallocated_count"
				page.reasons[reason] = true
			}
			if input.Mode == "review" {
				page.addReview(CurrentInventoryReviewItem{
					Reason: reason, Source: "physical_count", Name: count.Name, CountID: count.ID,
					QuantityMilli: strconv.FormatInt(count.QuantityMilli, 10), QuantityUnit: count.QuantityUnit,
					ObservedAt: count.CountedAt.UTC(),
				}, input)
			}
		}

		rows, err := tx.Query(ctx, compactStockLotsQuery, account)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			decision, evidence, err := readCompactStockLot(rows, counts, result.AsOf)
			if err != nil {
				return err
			}
			// Hash the full projection before text filtering or pagination.
			if err := encode.Encode([]any{decision, productVariant(evidence.product.Identity), productVariant(evidence.receiptIdentity)}); err != nil {
				return err
			}
			if !compactStockMatches(search, evidence) && !compactStockPackageConflictMatches(search, evidence, decision) {
				continue
			}
			page.add(decision, input)
		}
		return rows.Err()
	})
	if err != nil {
		return CurrentInventorySnapshot{}, err
	}
	result.Revision = hex.EncodeToString(revision.Sum(nil))
	if input.ExpectedRevision != "" && input.ExpectedRevision != result.Revision {
		result.Status = "revision_changed"
		return result, nil
	}
	page.finish(&result, input, query != "")
	return result, nil
}

func readCompactStockLot(row pgx.Row, counts []stockCountEvidence, day string) (compactStockDecision, stockProductEvidence, error) {
	var evidence stockProductEvidence
	var packageEvidence receiptPackageEvidence
	var decision compactStockDecision
	item := &decision.Item
	var quantity int64
	var receipt, bundleComponent bool
	p := &evidence.product
	err := row.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity,
		&item.LotID, &item.QuantityUnit, &quantity, &item.PurchasedAt, &item.ObservedAt, &item.ExpiresOn, &bundleComponent,
		&packageEvidence.barcodeCardID, &packageEvidence.barcodeIdentity, &packageEvidence.labelVariants, &receipt, &item.BundleParentLotID)
	if err != nil {
		return decision, evidence, err
	}
	item.PurchasedAt, item.ObservedAt = item.PurchasedAt.UTC(), item.ObservedAt.UTC()
	item.Name, item.ReceiptName = p.Name, evidence.lotName
	if item.Name == "" {
		item.Name = item.ReceiptName
	}
	if item.Name == item.ReceiptName {
		item.ReceiptName = ""
	}
	item.ExpiryStatus = stockExpiryStatus(item.ExpiresOn, day)
	item.Source = "manual_purchase"
	if bundleComponent {
		item.Source = "bundle_component"
	} else if receipt {
		item.Source = "receipt"
	}
	item.QuantityMilli = strconv.FormatInt(quantity, 10)
	item.Status = "calculated"
	item.IdentityStatus = "unverified"
	variant := productVariant(evidence.receiptIdentity)
	card := productVariant(p.Identity)
	variantConflict := card != nil && variant != nil && *variantKey(card) != *variantKey(variant)
	if p.Identity != nil || bundleComponent && p.ID != "" {
		item.ProductID = p.ID
		item.IdentityStatus = "verified_card"
		if card != nil {
			variant = card
		}
	}
	if variant != nil {
		item.Brand, item.Variant = variant.Brand, variant.Name
		item.PackageQuantityMilli, item.PackageUnit = strconv.FormatInt(variant.PackageQuantityMilli, 10), variant.PackageUnit
	}
	exact, possible := stockCountCoverage(counts, evidence, item.QuantityUnit, item.PurchasedAt, item.ObservedAt)
	if !exact && !possible {
		possible = compactStockCoveredByAlias(counts, evidence, *item)
	}
	switch {
	case item.ExpiryStatus == "expired":
		decision.Reason = "expired_lot"
	case exact || possible:
		decision.Reason = "physical_count_covers_lot"
	case variantConflict || compactStockSugarConflict(evidence) || packageEvidence.unresolved(p.ID, item.QuantityUnit, evidence.receiptIdentity):
		decision.Reason = "package_conflict"
	default:
		decision.Available = true
		if item.IdentityStatus == "unverified" {
			decision.Reason = "identity_unverified"
		}
	}
	return decision, evidence, nil
}

func (p *inventoryPage) add(decision compactStockDecision, input CurrentInventoryRequest) {
	if decision.Reason != "" {
		p.reasons[decision.Reason] = true
	}
	if input.Mode == "review" {
		if decision.Reason != "" {
			item := decision.Item
			name := item.ReceiptName
			if name == "" {
				name = item.Name
			}
			p.addReview(CurrentInventoryReviewItem{
				Reason: decision.Reason, Source: item.Source, Name: name, LotID: item.LotID, BundleParentLotID: item.BundleParentLotID,
				QuantityUnit: item.QuantityUnit, ObservedAt: item.ObservedAt,
			}, input)
		}
		return
	}
	if !decision.Available {
		return
	}
	item := decision.Item
	key := item.ProductID
	if key == "" {
		key = item.LotID // Two unidentified lots are not evidence of one variant.
	}
	p.variants[key] = true
	if p.matches >= input.Offset && len(p.items) < input.Limit {
		p.items = append(p.items, item)
	}
	p.matches++
}

func (p *inventoryPage) addReview(item CurrentInventoryReviewItem, input CurrentInventoryRequest) {
	if p.matches >= input.Offset && len(p.reviewItems) < input.Limit {
		p.reviewItems = append(p.reviewItems, item)
	}
	p.matches++
}

func (p *inventoryPage) finish(result *CurrentInventorySnapshot, input CurrentInventoryRequest, search bool) {
	result.Items = p.items
	for _, reason := range []string{"identity_unverified", "package_conflict", "physical_count_covers_lot", "unallocated_count", "expired_lot"} {
		if p.reasons[reason] {
			result.CheckReasons = append(result.CheckReasons, reason)
		}
	}
	result.NeedsCheck = len(result.CheckReasons) > 0
	pageSize := len(p.items)
	if input.Mode == "review" {
		result.ReviewItems = p.reviewItems
		pageSize = len(p.reviewItems)
	}
	result.HasMore = input.Offset+pageSize < p.matches
	if result.HasMore {
		result.NextOffset = new(input.Offset + pageSize)
	}
	if input.Mode == "review" {
		switch {
		case result.NeedsCheck:
			result.Status = "needs_check"
		case p.matches > 0:
			result.Status = "observations"
		case search:
			result.Status = "no_match"
		default:
			result.Status = "empty"
		}
		return
	}
	switch {
	case search && len(p.variants) > 1:
		result.Status = "ambiguous"
	case search && p.matches > 0:
		result.Status = "matched"
		if p.reasons["identity_unverified"] || p.reasons["package_conflict"] {
			result.Status = "needs_check"
		}
		result.LotSelectionRequired = p.matches > 1
	case p.matches > 0:
		result.Status = "available"
	case result.NeedsCheck:
		result.Status = "needs_check"
	case search:
		result.Status = "no_match"
	default:
		result.Status = "empty"
	}
}

// Alias expansion can hide an uncertain old lot but cannot allocate a count
// to one package or make that lot available.
func compactStockCoveredByAlias(counts []stockCountEvidence, evidence stockProductEvidence, lot CurrentInventoryItem) bool {
	for _, count := range counts {
		if count.count.QuantityUnit == lot.QuantityUnit && len(count.query.terms) != 0 &&
			(!lot.PurchasedAt.After(count.count.CountedAt) || !lot.ObservedAt.After(count.count.CountedAt)) &&
			compactStockMatches(count.query, evidence) {
			return true
		}
	}
	return false
}
func compactStockCountMatches(query purchasedProductQuery, count stockCountEvidence) bool {
	if query.packageUnit != "" && count.query.packageUnit != "" &&
		(query.packageUnit != count.query.packageUnit || query.packageQuantityMilli != count.query.packageQuantityMilli) {
		return false
	}
	return compactStockTextMatches(query.terms, strings.Join(count.query.terms, " "), nil, "")
}

// A conflicting label can warn about a possible match, but the lot remains
// excluded from availability for either of its disagreeing packages.
func compactStockPackageConflictMatches(query purchasedProductQuery, evidence stockProductEvidence, decision compactStockDecision) bool {
	if decision.Reason != "package_conflict" || query.packageUnit == "" {
		return false
	}
	card, receipt := productVariant(evidence.product.Identity), productVariant(evidence.receiptIdentity)
	if !(card != nil && query.compatiblePackage(card) || receipt != nil && query.compatiblePackage(receipt)) {
		return false
	}
	return compactStockMatches(purchasedProductQuery{terms: query.terms}, evidence)
}

func compactStockMatches(query purchasedProductQuery, evidence stockProductEvidence) bool {
	card, receipt := productVariant(evidence.product.Identity), productVariant(evidence.receiptIdentity)
	if query.packageUnit != "" && ((card == nil && receipt == nil) || !query.compatiblePackage(card) || !query.compatiblePackage(receipt)) {
		return false
	}
	var receiptBrand string
	if receipt == nil && card != nil {
		receiptBrand = card.Brand
	}
	matchCard := compactStockTextMatches(query.terms, evidence.product.Name, card, "")
	matchReceipt := compactStockTextMatches(query.terms, evidence.lotName, receipt, receiptBrand)
	if slices.Contains(query.terms, "энергетик") && slices.Contains(stockSugarLabelTerms(query.terms, true), sugarFreeStockLabel) {
		// One matching label does not override an explicit opposite claim.
		return matchCard && !contradictsSugarFreeLabel(productWords(withProductVariantName(evidence.lotName, receipt))) ||
			matchReceipt && !contradictsSugarFreeLabel(productWords(withProductVariantName(evidence.product.Name, card)))
	}
	return matchCard || matchReceipt
}

func containsStockTerms(terms, words []string) bool {
	for _, term := range terms {
		found := false
		for _, word := range words {
			if term == word {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Explicit aliases avoid inferring that unrelated products with similar prefixes
// are interchangeable. Exact brand, variant, and package words still narrow a match.
func normalizeStockWords(words []string) []string {
	for i, word := range words {
		switch word {
		case "энергос", "энергоса", "энергосу", "энергосом", "энергосы",
			"энергетика", "энергетику", "энергетиком", "энергетики", "энергетиков":
			words[i] = "энергетик"
		case "курицы", "курицу", "курицей":
			words[i] = "курица"
		case "фарша", "фаршем", "фаршу":
			words[i] = "фарш"
		case "пельменей", "пельменями", "пельменям":
			words[i] = "пельмени"
		case "йогурта", "йогуртом", "йогурты", "йогуртов":
			words[i] = "йогурт"
		}
	}
	for i := 1; i < len(words); i++ {
		switch words[i] {
		case "напиток", "напитка", "напитку", "напитком", "напитки", "напитков":
			switch words[i-1] {
			case "энергетический", "энергетического", "энергетическому", "энергетическим",
				"энергетические", "энергетических", "энергетическими", "энергетическом":
				words[i-1] = "энергетик"
				return append(words[:i], words[i+1:]...)
			}
		}
	}
	return words
}
