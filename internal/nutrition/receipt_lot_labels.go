package nutrition

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RecordReceiptLotLabel uses only receipt and card evidence from this account.
// A label does not change purchase quantities or correct conflicting identities.
func (s *Store) RecordReceiptLotLabel(ctx context.Context, account, operation, lotID, origin string, input PackageReadingInput) (PackageReading, error) {
	lotID, valid := canonicalUUID(lotID)
	if !valid {
		return PackageReading{}, InvalidStockInput{Field: "lot_id"}
	}
	origin = strings.TrimSuffix(origin, "/")
	base, err := url.Parse(origin)
	if err != nil || !validProductNutrientSource(origin) || base.Scheme != "https" || base.Path != "" || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || strings.Contains(origin, "#") {
		return PackageReading{}, InvalidPackageReading{Field: "source_url"}
	}
	if input.CompositionVersionID != nil {
		return PackageReading{}, InvalidPackageReading{Field: "composition_version_id"}
	}
	input.Panels = slices.Clone(input.Panels)
	for i, panel := range input.Panels {
		if panel.SourceURL != "" || panel.ImageSHA256 != "" {
			return PackageReading{}, InvalidPackageReading{Field: "panels"}
		}
		// Validate and fingerprint a stable trusted origin. The actual reading
		// URL is assigned only on the first insert.
		input.Panels[i].SourceURL = origin
	}
	input, err = normalizePackageReading(input)
	if err != nil {
		return PackageReading{}, err
	}
	if input.Identity.GTIN == "" {
		return PackageReading{}, ErrPackageIdentityMismatch
	}
	intent := input
	intent.Identity.Variant = variantKey(input.Identity.Variant)
	fingerprint, err := mealOperationFingerprint("receipt_lot_label", struct {
		LotID string
		Input PackageReadingInput
	}{lotID, intent})
	if err != nil {
		return PackageReading{}, err
	}
	var reading PackageReading
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		previous, found, err := previousPackageReading(ctx, tx, account, operation, fingerprint)
		if err != nil || found {
			reading = previous
			return err
		}
		productID, err := receiptLabelProduct(ctx, tx, account, lotID, input.Identity)
		if err != nil {
			return err
		}
		var readingID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&readingID); err != nil {
			return err
		}
		for i := range input.Panels {
			input.Panels[i].SourceURL = origin + "/v1/products/" + productID + "/package-readings/" + readingID
			if !validPackageReadingSource(input.Panels[i].SourceURL) {
				return InvalidPackageReading{Field: "panels"}
			}
		}
		if err := savePackageReading(ctx, tx, account, operation, productID, input, fingerprint, &readingID, &reading); err != nil {
			return err
		}
		return bindReceiptComposition(ctx, tx, account, lotID, &reading)
	})
	if err != nil {
		return PackageReading{}, err
	}
	return reading, nil
}

func receiptLabelProduct(ctx context.Context, tx pgx.Tx, account, lotID string, input ProductIdentity) (string, error) {
	var identity *ProductIdentity
	var linkedID, barcodeID, unit string
	var quantity int64
	err := tx.QueryRow(ctx, `SELECT i.identity, COALESCE(i.product_id::text, ''), COALESCE(barcode.id::text, ''),
		COALESCE(i.quantity_unit, ''), COALESCE(i.quantity_milli, 0)
		FROM inventory_lots l
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		`+receiptBarcodeCard+` WHERE l.account_id=$1 AND l.id=$2`, account, lotID).
		Scan(&identity, &linkedID, &barcodeID, &unit, &quantity)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrStockLotNotFound
	}
	if err != nil {
		return "", err
	}
	if identity == nil || identity.GTIN != input.GTIN || identity.Variant == nil || *variantKey(identity.Variant) != *variantKey(input.Variant) ||
		barcodeID == "" || (linkedID != "" && linkedID != barcodeID) {
		return "", ErrPackageIdentityMismatch
	}
	// The receipt stores the single-package variant separately from the total
	// purchased quantity. Do not infer the former from the latter.
	packageQuantity := identity.Variant.PackageQuantityMilli
	if unit == "piece" {
		packageQuantity = 1000
	} else if unit != identity.Variant.PackageUnit {
		return "", ErrPackageIdentityMismatch
	}
	if packageQuantity <= 0 || quantity <= 0 || quantity%packageQuantity != 0 {
		return "", ErrPackageIdentityMismatch
	}
	return barcodeID, nil
}
