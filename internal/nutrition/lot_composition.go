package nutrition

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// A barcode alone does not establish a single package size. Keep this
// evidence local to the receipt lot, even when the label is incomplete.
func bindReceiptComposition(ctx context.Context, tx pgx.Tx, account, lot string, reading *PackageReading) error {
	var barcodeOnly bool
	if err := tx.QueryRow(ctx, `SELECT identity->'variant' IS NULL FROM food_products WHERE account_id=$1 AND id=$2`, account, reading.ProductID).Scan(&barcodeOnly); err != nil || !barcodeOnly {
		return err
	}
	points := confirmedNutrientEvidence(&reading.Identity, reading, nil)
	if len(points) == len(confirmableNutrientCodes) {
		var id pgtype.UUID
		if err := id.Scan(reading.ProductID); err != nil {
			return err
		}
		v, err := saveProductComposition(ctx, tx, account, id, ProductCompositionInput{SourceURL: points[0].SourceURL, Nutrients: points})
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE food_product_composition_versions SET source_lot_id=$3 WHERE account_id=$1 AND id=$2`, account, v.ID, lot); err != nil {
			return err
		}
		reading.CompositionVersionID = &v.ID
		if err := confirmPendingMealProteinForLot(ctx, tx, account, v, &lot); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE product_package_readings SET source_lot_id=$3, composition_version_id=$4 WHERE account_id=$1 AND id=$2`, account, reading.ID, lot, reading.CompositionVersionID)
	return err
}

func mealLabelSource(ctx context.Context, tx pgx.Tx, account string, input CreateMeal) (mealProductProtein, error) {
	lot := input.SourceLotID
	if input.StockDebit != nil {
		lot = input.StockDebit.LotID
	}
	if lot != "" {
		var linked, needsLotLabel bool
		var readingID *string
		err := tx.QueryRow(ctx, `SELECT COALESCE(i.product_id=$3,false),r.id::text,
  (i.identity->'variant' IS NOT NULL AND p.identity->'variant' IS NULL
   AND COALESCE(i.identity->>'gtin' = p.identity->>'gtin',false))
 FROM inventory_lots l
 LEFT JOIN food_receipt_items i ON (i.account_id,i.receipt_id,i.position)=(l.account_id,l.receipt_id,l.item_position)
 LEFT JOIN food_products p ON (p.account_id,p.id)=(i.account_id,i.product_id)
 LEFT JOIN LATERAL (SELECT id FROM product_package_readings WHERE account_id=$1 AND source_lot_id=$2 AND product_id=$3 ORDER BY recorded_at DESC,id DESC LIMIT 1) r ON true
 WHERE l.account_id=$1 AND l.id=$2`, account, lot, *input.ProductID).Scan(&linked, &readingID, &needsLotLabel)
		if errors.Is(err, pgx.ErrNoRows) {
			return mealProductProtein{}, ErrStockLotNotFound
		}
		if err != nil {
			return mealProductProtein{}, err
		}
		if input.SourceLotID != "" || readingID != nil || needsLotLabel {
			if !linked {
				return mealProductProtein{}, ErrStockProductMismatch
			}
			if err := checkReceiptPackageForDebit(ctx, tx, account, lot); err != nil {
				return mealProductProtein{}, err
			}
		}
		// Another receipt may have established the size for this barcode.
		// Preserve the actual lot while waiting for its own label.
		if needsLotLabel && readingID == nil {
			source, err := readMealProductProtein(ctx, tx, account, *input.ProductID, input.ProteinEstimate)
			if source.versionID == nil {
				source.sourceLot = lot
			}
			return source, err
		}
		if readingID != nil {
			reading, err := readPackageReading(tx.QueryRow(ctx, packageReadingByID, account, *input.ProductID, *readingID))
			if err != nil {
				return mealProductProtein{}, err
			}
			if _, err := receiptLabelProduct(ctx, tx, account, lot, reading.Identity); err != nil {
				return mealProductProtein{}, err
			}
			if reading.CompositionVersionID != nil {
				bound, err := pinnedLot(ctx, tx, account, reading.CompositionVersionID)
				if err != nil {
					return mealProductProtein{}, err
				}
				if bound == nil || *bound != lot {
					return mealProductProtein{}, ErrStockProductMismatch
				}
				var id pgtype.UUID
				if err := id.Scan(*reading.CompositionVersionID); err != nil {
					return mealProductProtein{}, err
				}
				density, _, err := readCompositionProtein(ctx, tx, account, id)
				return mealProductProtein{sourceLot: lot, versionID: reading.CompositionVersionID, exact: density}, err
			}
			estimate := input.ProteinEstimate
			if estimate == nil {
				estimate = packageProteinEstimate(reading)
			}
			return mealProductProtein{sourceLot: lot, estimate: estimate}, nil
		}
	}
	return readMealProductProtein(ctx, tx, account, *input.ProductID, input.ProteinEstimate)
}

func pinnedLot(ctx context.Context, tx pgx.Tx, account string, version *string) (*string, error) {
	if version == nil {
		return nil, nil
	}
	var lot *string
	err := tx.QueryRow(ctx, `SELECT to_jsonb(v)->>'source_lot_id' FROM food_product_composition_versions v WHERE account_id=$1 AND id=$2`, account, *version).Scan(&lot)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrProductCompositionNotFound
	}
	return lot, err
}

// Keep the receipt association even for a partial label with only an estimate.
// Older schema fixtures have no such association.
func mealSourceLot(ctx context.Context, tx pgx.Tx, account, id string) (*string, error) {
	var lot *string
	err := tx.QueryRow(ctx, `SELECT to_jsonb(m)->>'source_lot_id' FROM meals m WHERE account_id=$1 AND id=$2`, account, id).Scan(&lot)
	return lot, err
}

func checkMealSourceLot(ctx context.Context, tx pgx.Tx, account, id, target string) error {
	lot, err := mealSourceLot(ctx, tx, account, id)
	if err != nil {
		return err
	}
	if lot != nil && *lot != target {
		return ErrStockProductMismatch
	}
	return nil
}
