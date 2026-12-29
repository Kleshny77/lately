package nutrition

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type LotPackage struct {
	PurchasedProductCandidate
	LotID         string `json:"lot_id"`
	ReceiptID     string `json:"receipt_id"`
	Position      int    `json:"item_position"`
	QuantityMilli int64  `json:"purchased_quantity_milli"`
	Unit          string `json:"purchased_unit"`
	PackageSource string `json:"package_source"`
}

// ReceiptLotPackage reads only the receipt line linked to this account's lot.
// A depleted lot is still useful as evidence of its original package size.
func (s *Store) ReceiptLotPackage(ctx context.Context, account, lotID string) (LotPackage, error) {
	id, valid := canonicalUUID(lotID)
	if !valid {
		return LotPackage{}, ErrStockLotNotFound
	}
	var candidate LotPackage
	var stock stockProductEvidence
	var evidence receiptPackageEvidence
	var unit string
	p := &stock.product
	err := s.db.QueryRow(ctx, `SELECT l.id::text,i.receipt_id::text,i.position,i.quantity_milli,i.quantity_unit, COALESCE(p.id::text, ''), COALESCE(p.name, ''), p.identity,
		i.name, i.identity, l.quantity_unit, `+receiptPackageEvidenceColumns+`
		FROM inventory_lots l
		JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		LEFT JOIN food_products p ON (p.account_id, p.id) = (i.account_id, i.product_id)
		`+receiptBarcodeCard+`
		WHERE l.account_id=$1 AND l.id=$2`, account, id).Scan(
		&candidate.LotID, &candidate.ReceiptID, &candidate.Position, &candidate.QuantityMilli, &candidate.Unit, &p.ID, &p.Name, &p.Identity, &stock.lotName, &stock.receiptIdentity, &unit,
		&evidence.barcodeCardID, &evidence.barcodeIdentity, &evidence.labelVariants)
	if errors.Is(err, pgx.ErrNoRows) {
		return LotPackage{}, ErrStockLotNotFound
	}
	if err != nil {
		return LotPackage{}, err
	}
	if receiptLotConflict(stock, evidence, unit) {
		return LotPackage{}, ErrStockProductMismatch
	}
	candidate.Product = *p
	candidate.ReceiptName = stock.lotName
	candidate.PackageSource = "unknown"
	if productVariant(p.Identity) != nil {
		candidate.PackageSource = "product_card"
	}
	if productVariant(stock.receiptIdentity) != nil {
		candidate.PackageSource = "receipt_line"
		candidate.ReceiptVariant = productVariant(stock.receiptIdentity)
	}
	return candidate, nil
}

func receiptLotConflict(stock stockProductEvidence, evidence receiptPackageEvidence, unit string) bool {
	p := &stock.product
	return stockIdentityConflict(stock) || evidence.unresolved(p.ID, unit, stock.receiptIdentity) ||
		(evidence.barcodeCardID != "" && p.ID != "" && evidence.barcodeCardID != p.ID) ||
		(p.Identity != nil && stock.receiptIdentity != nil && p.Identity.GTIN != "" && stock.receiptIdentity.GTIN != "" && p.Identity.GTIN != stock.receiptIdentity.GTIN)
}
