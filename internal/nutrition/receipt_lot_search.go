package nutrition

import (
	"context"
	"time"
)

// ReceiptLotRef identifies the exact purchased receipt line behind a lot.
type ReceiptLotRef struct {
	LotID         string          `json:"lot_id"`
	ReceiptID     string          `json:"receipt_id"`
	Position      int             `json:"item_position"`
	ReceiptName   string          `json:"receipt_name"`
	PurchasedAt   time.Time       `json:"purchased_at"`
	QuantityMilli int64           `json:"purchased_quantity_milli"`
	Unit          string          `json:"purchased_unit"`
	PackageSource string          `json:"package_source"`
	Variant       *ProductVariant `json:"variant,omitempty"`
}

// SearchReceiptLots finds receipt evidence without assuming that a purchase
// is still in stock. Distinct receipt lines remain distinct results.
func (s *Store) SearchReceiptLots(ctx context.Context, account, query string) ([]ReceiptLotRef, bool, error) {
	search, err := parsePurchasedProductQuery(query)
	if err != nil {
		return nil, false, err
	}
	search.terms = normalizeStockWords(search.terms)
	rows, err := s.db.Query(ctx, `SELECT l.id::text, i.receipt_id::text, i.position, i.name, r.purchased_at, i.quantity_milli, i.quantity_unit,
		COALESCE(p.id::text, ''), COALESCE(p.name, ''), p.identity, i.identity, l.quantity_unit,
		`+receiptPackageEvidenceColumns+`
		FROM inventory_lots l
		JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		JOIN food_receipts r ON (r.account_id, r.id) = (i.account_id, i.receipt_id)
		LEFT JOIN food_products p ON (p.account_id, p.id) = (i.account_id, i.product_id)
		`+receiptBarcodeCard+`
		WHERE l.account_id=$1 AND r.purchased_at <= statement_timestamp()
		ORDER BY r.purchased_at DESC, i.receipt_id, i.position, l.id`, account)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := make([]ReceiptLotRef, 0, maxPurchasedProductCandidates)
	for rows.Next() {
		var ref ReceiptLotRef
		var stock stockProductEvidence
		var evidence receiptPackageEvidence
		var unit string
		p := &stock.product
		if err := rows.Scan(&ref.LotID, &ref.ReceiptID, &ref.Position, &ref.ReceiptName, &ref.PurchasedAt, &ref.QuantityMilli, &ref.Unit,
			&p.ID, &p.Name, &p.Identity, &stock.receiptIdentity, &unit,
			&evidence.barcodeCardID, &evidence.barcodeIdentity, &evidence.labelVariants); err != nil {
			return nil, false, err
		}
		stock.lotName = ref.ReceiptName
		if receiptLotConflict(stock, evidence, unit) || !compactStockMatches(search, stock) {
			continue
		}
		if len(result) == maxPurchasedProductCandidates {
			return result, true, nil
		}
		ref.PackageSource = "unknown"
		if productVariant(p.Identity) != nil {
			ref.PackageSource = "product_card"
			ref.Variant = productVariant(p.Identity)
		}
		if productVariant(stock.receiptIdentity) != nil {
			ref.PackageSource = "receipt_line"
			ref.Variant = productVariant(stock.receiptIdentity)
		}
		result = append(result, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return result, false, nil
}
