package nutrition

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type CurrentStockResolution struct {
	Status                 string                    `json:"status"`
	Candidates             []CurrentStockProduct     `json:"candidates"`
	ExpiryChecks           []CurrentStockExpiryCheck `json:"expiry_checks,omitempty"`
	ExpiryChecksHaveMore   bool                      `json:"expiry_checks_have_more,omitempty"`
	ExpiryAsOf             string                    `json:"expiry_as_of"`
	HistoricalLots         []CurrentStockProduct     `json:"historical_lots,omitempty"`
	HistoricalHasMore      bool                      `json:"historical_has_more,omitempty"`
	CountObservations      []CurrentStockCount       `json:"count_observations"`
	HasPurchaseHistory     bool                      `json:"has_purchase_history"`
	HasMore                bool                      `json:"has_more"`
	NeedsCheck             bool                      `json:"needs_check"`
	NeedsPackagePhoto      bool                      `json:"-"`
	UnlinkedReceiptLots    []UnlinkedReceiptLot      `json:"-"`
	ReceiptLabelLots       []ReceiptLabelLot         `json:"-"`
	HistoricalReceiptNames []string                  `json:"-"`
}

// UnlinkedReceiptLot carries the known physical quantity separately from
// matched products. An available lot still may lack a verified product ID.
type UnlinkedReceiptLot struct {
	CurrentStockLot
	Name    string
	Variant *ProductVariant
}

// ReceiptLabelLot identifies a receipt needing package verification without
// implying that its recorded balance is available for a stock debit.
type ReceiptLabelLot struct {
	LotID    string
	Name     string
	Identity ProductIdentity
}

type CurrentStockProduct struct {
	ProductID string               `json:"product_id"`
	Name      string               `json:"name"`
	Variant   *CurrentStockVariant `json:"variant,omitempty"`
	Lots      []CurrentStockLot    `json:"lots"`
}

type CurrentStockVariant struct {
	Brand                string `json:"brand"`
	Name                 string `json:"name"`
	PackageQuantityMilli string `json:"package_quantity_milli"`
	PackageUnit          string `json:"package_unit"`
}

type CurrentStockLot struct {
	LotID         string  `json:"lot_id"`
	QuantityMilli string  `json:"quantity_milli"`
	QuantityUnit  string  `json:"quantity_unit"`
	ExpiresOn     *string `json:"expires_on,omitempty"`
	ExpiryStatus  string  `json:"expiry_status"`
}

type CurrentStockExpiryCheck struct {
	CurrentStockLot
	ProductID string `json:"product_id,omitempty"`
	Name      string `json:"name"`
}

type CurrentStockCount struct {
	CountID       string    `json:"count_id"`
	Name          string    `json:"name"`
	QuantityMilli string    `json:"quantity_milli"`
	QuantityUnit  string    `json:"quantity_unit"`
	CountedAt     time.Time `json:"counted_at"`
}

func StockCountObservation(count StockCount) CurrentStockCount {
	return CurrentStockCount{
		CountID: count.ID, Name: count.Name, QuantityMilli: strconv.FormatInt(count.QuantityMilli, 10),
		QuantityUnit: count.QuantityUnit, CountedAt: count.CountedAt.UTC(),
	}
}

const (
	maxCurrentStockProducts     = 5
	maxCurrentStockLots         = 10
	maxCurrentStockCounts       = 5
	maxCurrentStockExpiryChecks = 10
)

type stockCountEvidence struct {
	count             StockCount
	key               string
	query             purchasedProductQuery
	compatiblePackage bool
	shown             bool
}

type stockProductEvidence struct {
	product         Product
	lotName         string
	receiptIdentity *ProductIdentity
}

func (e stockProductEvidence) matches(search purchasedProductQuery) bool {
	return search.matches(e.product, e.lotName, productVariant(e.receiptIdentity))
}

const stockLotEvidenceColumns = `COALESCE(p.id::text, ''), COALESCE(p.name, ''), p.identity,
	COALESCE(i.name, l.manual_name), i.identity`
const stockLotPurchaseTime = `COALESCE(r.purchased_at, l.manual_purchased_at)`
const stockLotEvidenceSources = `FROM inventory_lots l
LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
LEFT JOIN food_receipts r ON (r.account_id, r.id) = (l.account_id, l.receipt_id)
LEFT JOIN food_products p ON p.account_id = l.account_id AND p.id = COALESCE(i.product_id, l.manual_product_id)`

const currentStockLotColumns = stockLotEvidenceColumns + `,
	l.id::text, l.quantity_unit, l.remaining_quantity_milli,
	` + stockLotPurchaseTime + `, l.received_at, to_char(l.expires_on, 'YYYY-MM-DD'), l.bundle_parent_lot_id IS NOT NULL, ` + receiptPackageEvidenceColumns

const currentStockLotSources = stockLotEvidenceSources + `
` + receiptBarcodeCard + `
WHERE l.account_id = $1 AND l.remaining_quantity_milli > 0
	AND ` + stockLotPurchaseTime + ` <= transaction_timestamp()
	AND l.received_at <= transaction_timestamp()`

const currentStockLotsQuery = `SELECT ` + currentStockLotColumns + `
` + currentStockLotSources + `
ORDER BY p.name, p.id, l.id`

func (s *Store) ResolveCurrentStock(ctx context.Context, account, query string) (CurrentStockResolution, error) {
	return s.resolveCurrentStock(ctx, account, query, false, time.Now())
}

func (s *Store) ResolveStockForMealCorrection(ctx context.Context, account, query string) (CurrentStockResolution, error) {
	return s.resolveCurrentStock(ctx, account, query, true, time.Now())
}

func (s *Store) resolveCurrentStock(ctx context.Context, account, query string, includeHistorical bool, at time.Time) (CurrentStockResolution, error) {
	search, err := parsePurchasedProductQuery(query)
	if err != nil {
		return CurrentStockResolution{}, err
	}
	search.terms = normalizeStockWords(search.terms)
	result := CurrentStockResolution{
		Candidates: []CurrentStockProduct{}, CountObservations: []CurrentStockCount{},
		ExpiryAsOf: s.inventoryDay(at),
	}
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		counts, err := currentStockCountEvidence(ctx, tx, account, search)
		if err != nil {
			return err
		}
		if err := collectCurrentStockLots(ctx, tx, account, search, counts, includeHistorical, &result); err != nil {
			return err
		}
		for _, evidence := range counts {
			if !evidence.shown {
				continue
			}
			if len(result.CountObservations) == maxCurrentStockCounts {
				result.HasMore = true
				break
			}
			replaced, err := countSupersededByGroup(ctx, tx, account, evidence.count, counts)
			if err != nil {
				return err
			}
			if replaced {
				continue
			}
			result.CountObservations = append(result.CountObservations, StockCountObservation(evidence.count))
		}
		if !result.HasPurchaseHistory || len(result.CountObservations) > 0 {
			found, names, err := matchingPurchaseHistory(ctx, tx, account, search, len(result.CountObservations) > 0)
			if err != nil {
				return err
			}
			result.HasPurchaseHistory = result.HasPurchaseHistory || found
			result.HistoricalReceiptNames = names
		}
		return nil
	})
	if err != nil {
		return CurrentStockResolution{}, err
	}

	switch {
	case result.HasMore || len(result.Candidates) > 1:
		result.Status = "ambiguous"
	case result.NeedsPackagePhoto:
		result.Status = "needs_check"
	case len(result.Candidates) == 1:
		result.Status = "matched"
	case result.NeedsCheck || len(result.ExpiryChecks) != 0:
		result.Status = "needs_check"
		result.NeedsCheck = true
	case len(result.CountObservations) > 0:
		result.Status = "counted_only"
	case result.HasPurchaseHistory:
		result.Status = "history_only"
	default:
		result.Status = "no_match"
	}
	return result, nil
}

func currentStockCountEvidence(ctx context.Context, tx pgx.Tx, account string, search purchasedProductQuery) ([]stockCountEvidence, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (name_key, quantity_unit)
		name_key, id::text, name, quantity_milli, quantity_unit, counted_at
		FROM inventory_counts WHERE account_id = $1
		ORDER BY name_key, quantity_unit, counted_at DESC`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var counts []stockCountEvidence
	for rows.Next() {
		var evidence stockCountEvidence
		count := &evidence.count
		if err := rows.Scan(&evidence.key, &count.ID, &count.Name, &count.QuantityMilli, &count.QuantityUnit, &count.CountedAt); err != nil {
			return nil, err
		}
		evidence.query, _ = parseStockCountName(count.Name)
		evidence.compatiblePackage = search.packageUnit == "" || evidence.query.packageUnit == "" ||
			search.packageUnit == evidence.query.packageUnit && search.packageQuantityMilli == evidence.query.packageQuantityMilli
		evidence.shown = evidence.compatiblePackage && containsProductWords(search.terms, count.Name)
		counts = append(counts, evidence)
	}
	return counts, rows.Err()
}

func collectCurrentStockLots(ctx context.Context, tx pgx.Tx, account string, search purchasedProductQuery, counts []stockCountEvidence, includeHistorical bool, result *CurrentStockResolution) error {
	rows, err := tx.Query(ctx, currentStockLotsQuery, account)
	if err != nil {
		return err
	}
	defer rows.Close()
	positions := make(map[string]int, maxCurrentStockProducts)
	var historicalPositions map[string]int
	if includeHistorical {
		historicalPositions = make(map[string]int, maxCurrentStockProducts)
	}
	for rows.Next() {
		var evidence stockProductEvidence
		var packageEvidence receiptPackageEvidence
		var bundleComponent bool
		var lot CurrentStockLot
		var quantity int64
		var purchasedAt, receivedAt time.Time
		p := &evidence.product
		if err := rows.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity,
			&lot.LotID, &lot.QuantityUnit, &quantity, &purchasedAt, &receivedAt, &lot.ExpiresOn, &bundleComponent,
			&packageEvidence.barcodeCardID, &packageEvidence.barcodeIdentity, &packageEvidence.labelVariants); err != nil {
			return err
		}
		unresolvedPackage := packageEvidence.unresolved(p.ID, lot.QuantityUnit, evidence.receiptIdentity)
		identityConflict := stockIdentityConflict(evidence)
		if unresolvedPackage && evidence.receiptIdentity.Variant == nil {
			// A total weight line could be relevant to any size of this product.
			nameOnly := purchasedProductQuery{terms: search.terms}
			if !evidence.matches(nameOnly) && !compactStockMatches(nameOnly, evidence) {
				continue
			}
		} else if !compactStockMatches(search, evidence) && !(identityConflict && evidence.matches(search)) {
			continue
		}
		result.HasPurchaseHistory = result.HasPurchaseHistory || !bundleComponent
		lot.QuantityMilli = strconv.FormatInt(quantity, 10)
		lot.ExpiryStatus = stockExpiryStatus(lot.ExpiresOn, result.ExpiryAsOf)
		expired := lot.ExpiryStatus == "expired"
		if expired {
			appendStockExpiryCheck(result, evidence, lot)
		}
		exact, possible := stockAvailabilityCountCoverage(counts, evidence, lot.QuantityUnit, purchasedAt, receivedAt)
		if !expired && !exact && !possible && !bundleComponent && evidence.receiptIdentity != nil &&
			evidence.receiptIdentity.GTIN != "" && evidence.receiptIdentity.Variant != nil &&
			packageEvidence.barcodeCardID != "" && (p.ID == "" || p.ID == packageEvidence.barcodeCardID) &&
			(unresolvedPackage || identityConflict || p.Identity == nil) && len(result.ReceiptLabelLots) < maxCurrentStockLots {
			result.ReceiptLabelLots = append(result.ReceiptLabelLots, ReceiptLabelLot{
				LotID: lot.LotID, Name: evidence.lotName, Identity: *evidence.receiptIdentity,
			})
		}
		if unresolvedPackage || identityConflict {
			if !expired && !exact && !possible {
				result.NeedsCheck = true
				result.NeedsPackagePhoto = true
			}
			continue
		}
		if p.Identity == nil && !bundleComponent {
			result.NeedsCheck = true
			if quantity > 0 && !expired && !exact && !possible && len(result.UnlinkedReceiptLots) < maxCurrentStockLots {
				result.UnlinkedReceiptLots = append(result.UnlinkedReceiptLots, UnlinkedReceiptLot{
					CurrentStockLot: lot, Name: evidence.lotName, Variant: productVariant(evidence.receiptIdentity),
				})
			}
			continue
		}
		if exact || possible {
			// A count is scoped to a label and unit. A broader matching label may
			// cover this variant, but it can never identify the counted lot.
			result.NeedsCheck = result.NeedsCheck || possible && !exact
			if includeHistorical {
				added := appendStockSearchLot(&result.HistoricalLots, historicalPositions, *p, lot)
				result.HistoricalHasMore = result.HistoricalHasMore || !added
			}
			continue
		}
		if expired {
			continue
		}
		added := appendStockSearchLot(&result.Candidates, positions, *p, lot)
		result.HasMore = result.HasMore || !added
	}
	return rows.Err()
}

func stockExpiryStatus(date *string, day string) string {
	switch {
	case date == nil:
		return "unknown"
	case *date < day:
		return "expired"
	case *date == day:
		return "today"
	default:
		return "future"
	}
}

func appendStockExpiryCheck(result *CurrentStockResolution, evidence stockProductEvidence, lot CurrentStockLot) {
	if len(result.ExpiryChecks) == maxCurrentStockExpiryChecks {
		result.ExpiryChecksHaveMore = true
		return
	}
	name := evidence.product.Name
	if name == "" {
		name = evidence.lotName
	}
	result.ExpiryChecks = append(result.ExpiryChecks, CurrentStockExpiryCheck{
		CurrentStockLot: lot, ProductID: evidence.product.ID, Name: name,
	})
}

func appendStockSearchLot(products *[]CurrentStockProduct, positions map[string]int, product Product, lot CurrentStockLot) bool {
	position, exists := positions[product.ID]
	if !exists {
		if len(*products) == maxCurrentStockProducts {
			return false
		}
		position = len(*products)
		positions[product.ID] = position
		candidate := CurrentStockProduct{ProductID: product.ID, Name: product.Name}
		if v := productVariant(product.Identity); v != nil {
			candidate.Variant = &CurrentStockVariant{
				Brand: v.Brand, Name: v.Name, PackageQuantityMilli: strconv.FormatInt(v.PackageQuantityMilli, 10), PackageUnit: v.PackageUnit,
			}
		}
		*products = append(*products, candidate)
	}
	candidate := &(*products)[position]
	if len(candidate.Lots) == maxCurrentStockLots {
		return false
	}
	candidate.Lots = append(candidate.Lots, lot)
	return true
}

// Alias expansion can hide an uncertain old lot but cannot allocate a count
// to one package or make that lot available.
func stockAvailabilityCountCoverage(counts []stockCountEvidence, evidence stockProductEvidence, unit string, purchasedAt, receivedAt time.Time) (exact, possible bool) {
	exact, possible = stockCountCoverage(counts, evidence, unit, purchasedAt, receivedAt)
	if exact || possible {
		return exact, possible
	}
	for i := range counts {
		count := &counts[i]
		if count.count.QuantityUnit != unit || len(count.query.terms) == 0 ||
			(purchasedAt.After(count.count.CountedAt) && receivedAt.After(count.count.CountedAt)) {
			continue
		}
		query := count.query
		query.terms = normalizeStockWords(slices.Clone(query.terms))
		if compactStockMatches(query, evidence) {
			possible = true
			if count.compatiblePackage {
				count.shown = true
			}
		}
	}
	return exact, possible
}

func stockIdentityConflict(evidence stockProductEvidence) bool {
	card, receipt := productVariant(evidence.product.Identity), productVariant(evidence.receiptIdentity)
	return card != nil && receipt != nil && *variantKey(card) != *variantKey(receipt) || compactStockSugarConflict(evidence)
}

func stockCountCoverage(counts []stockCountEvidence, evidence stockProductEvidence, unit string, purchasedAt, receivedAt time.Time) (exact, possible bool) {
	lotKey := stockCountNameKey(evidence.lotName)
	for i := range counts {
		count := &counts[i]
		if purchasedAt.After(count.count.CountedAt) && receivedAt.After(count.count.CountedAt) {
			continue
		}
		switch {
		case count.key == lotKey && count.count.QuantityUnit == unit:
			exact = true
		case count.key == lotKey, len(count.query.terms) != 0 && evidence.matches(count.query):
			possible = true
		default:
			continue
		}
		if count.compatiblePackage {
			count.shown = true
		}
	}
	return exact, possible
}

func matchingPurchaseHistory(ctx context.Context, tx pgx.Tx, account string, search purchasedProductQuery, collectNames bool) (bool, []string, error) {
	rows, err := tx.Query(ctx, `SELECT COALESCE(p.id::text, ''), COALESCE(p.name, ''), p.identity, i.name, i.identity, true AS is_receipt
		FROM food_receipt_items i
		JOIN food_receipts r ON (r.account_id, r.id) = (i.account_id, i.receipt_id)
		LEFT JOIN food_products p ON (p.account_id, p.id) = (i.account_id, i.product_id)
		WHERE i.account_id = $1 AND r.purchased_at <= transaction_timestamp()
		UNION ALL
		SELECT p.id::text, p.name, p.identity, l.manual_name, NULL::jsonb, false
		FROM inventory_lots l
		JOIN food_products p ON (p.account_id, p.id) = (l.account_id, l.manual_product_id)
		WHERE l.account_id = $1 AND l.manual_purchased_at <= transaction_timestamp() AND l.bundle_parent_lot_id IS NULL
		ORDER BY 6 DESC, 4`, account)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	found := false
	var names []string
	for rows.Next() {
		var evidence stockProductEvidence
		var receipt bool
		p := &evidence.product
		if err := rows.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity, &receipt); err != nil {
			return false, nil, err
		}
		if !evidence.matches(search) {
			continue
		}
		if !collectNames {
			return true, nil, nil
		}
		found = true
		if receipt && !slices.Contains(names, evidence.lotName) {
			names = append(names, evidence.lotName)
			if len(names) == maxCurrentStockProducts {
				break
			}
		}
	}
	return found, names, rows.Err()
}
