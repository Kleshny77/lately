package nutrition

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A barcode-only card can identify a package through its readings only while
// all accepted readings for that barcode identify the same variant.
func knownPackageReadingVariant(ctx context.Context, tx pgx.Tx, account, productID, gtin string) (*ProductVariant, bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT identity->'variant' FROM product_package_readings
		WHERE account_id=$1 AND product_id=$2 AND identity->>'gtin'=$3`, account, productID, gtin)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var known *ProductVariant
	for rows.Next() {
		var observed ProductVariant
		if err := rows.Scan(&observed); err != nil {
			return nil, false, err
		}
		if known != nil && *variantKey(known) != *variantKey(&observed) {
			return nil, false, nil
		}
		known = &observed
	}
	return known, true, rows.Err()
}

const receiptBarcodeCard = `LEFT JOIN food_products barcode ON barcode.account_id=i.account_id AND barcode.identity->>'gtin'=i.identity->>'gtin'`

const receiptBarcodeCardColumns = `COALESCE(barcode.id::text, ''), barcode.identity`

const receiptPackageEvidenceColumns = receiptBarcodeCardColumns + `, CASE
	WHEN barcode.id IS NOT NULL AND barcode.identity->'variant' IS NULL
		AND (i.identity->'variant' IS NOT NULL OR i.quantity_unit<>'piece') THEN (
		SELECT jsonb_agg(DISTINCT label.identity->'variant') FROM product_package_readings label
		WHERE label.account_id=i.account_id AND label.product_id=barcode.id AND label.identity->>'gtin'=i.identity->>'gtin'
	) END`

type receiptPackageEvidence struct {
	barcodeCardID   string
	barcodeIdentity *ProductIdentity
	labelVariants   []ProductVariant
}

func (e receiptPackageEvidence) appliesTo(productID string, receipt *ProductIdentity) bool {
	return e.barcodeIdentity != nil && receipt != nil && (productID == "" || productID == e.barcodeCardID)
}

func (e receiptPackageEvidence) unresolved(productID, unit string, receipt *ProductIdentity) bool {
	if !e.appliesTo(productID, receipt) {
		return false
	}
	if receipt.Variant == nil {
		return e.barcodeIdentity.Variant == nil && unit != "piece" && len(e.labelVariants) != 0
	}
	want := *variantKey(receipt.Variant)
	if e.barcodeIdentity.Variant != nil {
		return want != *variantKey(e.barcodeIdentity.Variant)
	}
	if productID == "" || len(e.labelVariants) == 0 {
		return true
	}
	for i := range e.labelVariants {
		if want != *variantKey(&e.labelVariants[i]) {
			return true
		}
	}
	return false
}

func checkReceiptPackageForDebit(ctx context.Context, tx pgx.Tx, account, lotID string) error {
	var unit string
	var stock stockProductEvidence
	var evidence receiptPackageEvidence
	p := &stock.product
	// A pre-manual-lot schema can still accept food debits during an upgrade.
	// Missing manual fields there are equivalent to NULL; receipt evidence
	// remains available, and current manual lots still join their exact card.
	err := tx.QueryRow(ctx, `SELECT COALESCE(p.id::text, ''), COALESCE(p.name, ''), p.identity,
		COALESCE(i.name, to_jsonb(l)->>'manual_name'), i.identity, l.quantity_unit, `+receiptBarcodeCardColumns+`
		FROM inventory_lots l
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		LEFT JOIN food_products p ON p.account_id=l.account_id AND p.id=COALESCE(i.product_id, (to_jsonb(l)->>'manual_product_id')::uuid)
		`+receiptBarcodeCard+` WHERE l.account_id=$1 AND l.id=$2`, account, lotID).
		Scan(&p.ID, &p.Name, &p.Identity, &stock.lotName, &stock.receiptIdentity, &unit, &evidence.barcodeCardID, &evidence.barcodeIdentity)
	productID, identity := p.ID, stock.receiptIdentity
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stockIdentityConflict(stock) {
		return ErrStockProductMismatch
	}
	if evidence.appliesTo(productID, identity) && evidence.barcodeIdentity.Variant == nil &&
		(identity.Variant != nil || unit != "piece") {
		observed, consistent, err := knownPackageReadingVariant(ctx, tx, account, evidence.barcodeCardID, identity.GTIN)
		if err != nil {
			return err
		}
		if !consistent {
			return ErrStockProductMismatch
		}
		if observed != nil {
			evidence.labelVariants = []ProductVariant{*observed}
		}
	}
	if evidence.unresolved(productID, unit, identity) {
		return ErrStockProductMismatch
	}
	return nil
}

const pendingReceiptPackageCondition = `account_id=$1 AND product_id IS NULL
	AND identity->>'gtin'=$3 AND identity->'variant' IS NOT NULL`

func queueReceiptPackageEvidence(ctx context.Context, tx pgx.Tx, account, productID, gtin string) error {
	_, err := tx.Exec(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id)
		SELECT $1::text, $2::uuid WHERE EXISTS (SELECT 1 FROM food_receipt_items WHERE `+pendingReceiptPackageCondition+`)
		ON CONFLICT (account_id, product_id) DO NOTHING`, account, productID, gtin)
	return err
}

func resolveReceiptPackageEvidence(ctx context.Context, tx pgx.Tx, job nutrientSearchJob) error {
	// The queue holds the job lock. Do not lock the product here because label
	// writers lock the product before requeueing its job.
	var identity *ProductIdentity
	if err := tx.QueryRow(ctx, `SELECT identity FROM food_products WHERE account_id=$1 AND id=$2`,
		job.account, job.productID).Scan(&identity); err != nil {
		return err
	}
	if identity == nil || identity.Variant != nil || identity.GTIN == "" {
		return nil
	}
	observed, consistent, err := knownPackageReadingVariant(ctx, tx, job.account, job.productID, identity.GTIN)
	if err != nil || !consistent || observed == nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT receipt_id::text, position, identity->'variant' FROM food_receipt_items
		WHERE account_id=$1 AND product_id IS NULL AND identity->>'gtin'=$2 AND identity->'variant' IS NOT NULL`, job.account, identity.GTIN)
	if err != nil {
		return err
	}
	defer rows.Close()
	type itemKey struct {
		receiptID string
		position  int
	}
	var matches []itemKey
	expected := variantKey(observed)
	for rows.Next() {
		var item itemKey
		var variant ProductVariant
		if err := rows.Scan(&item.receiptID, &item.position, &variant); err != nil {
			return err
		}
		if *expected == *variantKey(&variant) {
			matches = append(matches, item)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range matches {
		if _, err := tx.Exec(ctx, `UPDATE food_receipt_items SET product_id=$4
			WHERE account_id=$1 AND receipt_id=$2 AND position=$3 AND product_id IS NULL`, job.account, item.receiptID, item.position, job.productID); err != nil {
			return err
		}
	}
	return nil
}
