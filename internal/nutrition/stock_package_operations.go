package nutrition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const MaxStockBundleComponents = 20

var (
	ErrStockLotNeedsCountCheck = errors.New("the lot is covered by a physical inventory count")
	ErrStockLotAlreadyFinished = errors.New("the lot was already finished")
)

type StockBundleComponent struct {
	ProductID     string `json:"product_id"`
	QuantityMilli int64  `json:"quantity_milli"`
	QuantityUnit  string `json:"quantity_unit"`
}

type OpenStockBundleInput struct {
	Components []StockBundleComponent `json:"components"`
}

type OpenedStockBundle struct {
	ParentLotID string     `json:"parent_lot_id"`
	Components  []StockLot `json:"components"`
}

type FinishedStockLot struct {
	LotID      string    `json:"lot_id"`
	FinishedAt time.Time `json:"finished_at"`
}

type stockPackageLot struct {
	evidence                stockProductEvidence
	unit                    string
	received, remaining     int64
	purchasedAt, receivedAt time.Time
	expiry                  *string
	parentID                *string
	finishedAt              *time.Time
}

func lockStockPackageLot(ctx context.Context, tx pgx.Tx, account, lotID string) (stockPackageLot, error) {
	var lot stockPackageLot
	p := &lot.evidence.product
	err := tx.QueryRow(ctx, `SELECT `+stockLotEvidenceColumns+`,
		l.quantity_unit, l.received_quantity_milli, l.remaining_quantity_milli, `+stockLotPurchaseTime+`,
		l.received_at, l.expires_on::text, l.bundle_parent_lot_id::text, l.finished_at
		`+stockLotEvidenceSources+`
		WHERE l.account_id=$1 AND l.id=$2 FOR UPDATE OF l`, account, lotID).Scan(
		&p.ID, &p.Name, &p.Identity, &lot.evidence.lotName, &lot.evidence.receiptIdentity,
		&lot.unit, &lot.received, &lot.remaining, &lot.purchasedAt, &lot.receivedAt,
		&lot.expiry, &lot.parentID, &lot.finishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return stockPackageLot{}, ErrStockLotNotFound
	}
	return lot, err
}

func normalizeStockBundle(input OpenStockBundleInput) (OpenStockBundleInput, error) {
	if len(input.Components) < 2 || len(input.Components) > MaxStockBundleComponents {
		return OpenStockBundleInput{}, InvalidStockInput{Field: "components"}
	}
	components := append([]StockBundleComponent(nil), input.Components...)
	seen := make(map[string]bool, len(components))
	for i := range components {
		component := &components[i]
		field := fmt.Sprintf("components[%d].", i)
		id, valid := canonicalUUID(component.ProductID)
		if !valid || seen[id] {
			return OpenStockBundleInput{}, InvalidStockInput{Field: field + "product_id"}
		}
		if component.QuantityMilli > maxManualQuantityMilli {
			return OpenStockBundleInput{}, InvalidStockInput{Field: field + "quantity_milli"}
		}
		debit := StockDebit{QuantityMilli: component.QuantityMilli, QuantityUnit: component.QuantityUnit}
		if err := debit.validate(field); err != nil {
			return OpenStockBundleInput{}, err
		}
		component.ProductID = id
		seen[id] = true
	}
	return OpenStockBundleInput{Components: components}, nil
}

func (s *Store) OpenStockBundle(ctx context.Context, account, operation, lotID string, input OpenStockBundleInput) (OpenedStockBundle, bool, error) {
	input, err := normalizeStockBundle(input)
	if err != nil {
		return OpenedStockBundle{}, false, err
	}
	return applyStockPackageOperation(ctx, s, account, operation, lotID, "open_stock_bundle", input,
		func(tx pgx.Tx, lotID string, lot stockPackageLot, at time.Time, counts []stockCountEvidence) (OpenedStockBundle, int64, error) {
			if lot.parentID != nil || stockExpiryStatus(lot.expiry, s.inventoryDay(at)) == "expired" {
				return OpenedStockBundle{}, 0, InvalidStockInput{Field: "lot_id"}
			}
			if exact, possible := stockAvailabilityCountCoverage(counts, lot.evidence, lot.unit, lot.purchasedAt, lot.receivedAt); exact || possible {
				return OpenedStockBundle{}, 0, ErrStockLotNeedsCountCheck
			}
			if stockIdentityConflict(lot.evidence) {
				return OpenedStockBundle{}, 0, ErrStockProductMismatch
			}
			quantity, err := bundleOpeningQuantity(lot, input.Components)
			if err != nil {
				return OpenedStockBundle{}, 0, err
			}
			debit := StockDebit{LotID: lotID, QuantityMilli: quantity, QuantityUnit: lot.unit}
			if _, err := debitStockLotForFood(ctx, tx, account, debit); err != nil {
				return OpenedStockBundle{}, 0, err
			}
			result := OpenedStockBundle{ParentLotID: lotID, Components: make([]StockLot, 0, len(input.Components))}
			for _, component := range input.Components {
				if component.ProductID == lot.evidence.product.ID {
					return OpenedStockBundle{}, 0, InvalidStockInput{Field: "components"}
				}
				product, err := readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
					WHERE account_id=$1 AND id=$2`, account, component.ProductID))
				if err != nil {
					return OpenedStockBundle{}, 0, err
				}
				evidence := stockProductEvidence{product: product, lotName: product.Name}
				if exact, possible := stockAvailabilityCountCoverage(counts, evidence, component.QuantityUnit, lot.purchasedAt, at); exact || possible {
					return OpenedStockBundle{}, 0, ErrStockLotNeedsCountCheck
				}
				// Opening makes the component separately trackable but does not buy it again.
				child, err := readStockLot(tx.QueryRow(ctx, `INSERT INTO inventory_lots
					(account_id, bundle_parent_lot_id, manual_product_id, manual_name, manual_purchased_at,
					received_at, expires_on, received_quantity_milli, remaining_quantity_milli, quantity_unit)
					VALUES ($1,$2,$3,$4,$5,$6,$7::text::date,$8,$8,$9) RETURNING `+stockLotColumns,
					account, lotID, product.ID, product.Name, lot.purchasedAt, at, lot.expiry, component.QuantityMilli, component.QuantityUnit))
				if err != nil {
					return OpenedStockBundle{}, 0, err
				}
				result.Components = append(result.Components, child)
			}
			return result, quantity, nil
		})
}

func bundleOpeningQuantity(lot stockPackageLot, components []StockBundleComponent) (int64, error) {
	if lot.unit == "piece" {
		return 1000, nil
	}
	if lot.remaining != lot.received {
		return 0, ErrInsufficientStock
	}
	remaining := lot.received
	for _, component := range components {
		if component.QuantityUnit != lot.unit {
			return 0, ErrStockUnitMismatch
		}
		if component.QuantityMilli > remaining {
			return 0, InvalidStockInput{Field: "components"}
		}
		remaining -= component.QuantityMilli
	}
	if remaining != 0 {
		return 0, InvalidStockInput{Field: "components"}
	}
	return lot.received, nil
}

func (s *Store) FinishStockLot(ctx context.Context, account, operation, lotID string) (FinishedStockLot, bool, error) {
	return applyStockPackageOperation(ctx, s, account, operation, lotID, "finish_stock_lot", nil,
		func(tx pgx.Tx, lotID string, lot stockPackageLot, at time.Time, _ []stockCountEvidence) (FinishedStockLot, int64, error) {
			_, err := tx.Exec(ctx, `UPDATE inventory_lots SET remaining_quantity_milli=0, finished_at=$3
			WHERE account_id=$1 AND id=$2`, account, lotID, at)
			return FinishedStockLot{LotID: lotID, FinishedAt: at}, lot.remaining, err
		})
}

func applyStockPackageOperation[T any](ctx context.Context, s *Store, account, operation, lotID, command string, input any,
	apply func(pgx.Tx, string, stockPackageLot, time.Time, []stockCountEvidence) (T, int64, error)) (T, bool, error) {
	var result T
	id, valid := canonicalUUID(lotID)
	if !valid {
		return result, false, InvalidStockInput{Field: "lot_id"}
	}
	fingerprint, err := mealOperationFingerprint(command, struct {
		LotID string
		Input any
	}{id, input})
	if err != nil {
		return result, false, err
	}
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var previous, receipt []byte
		err := tx.QueryRow(ctx, `SELECT fingerprint, response FROM stock_package_operations
			WHERE account_id=$1 AND operation_id=$2`, account, operation).Scan(&previous, &receipt)
		if err == nil {
			if !bytes.Equal(previous, fingerprint[:]) {
				return ErrOperationReuse
			}
			return json.Unmarshal(receipt, &result)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		lot, err := lockStockPackageLot(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if lot.finishedAt != nil {
			return ErrStockLotAlreadyFinished
		}
		counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
		if err != nil {
			return err
		}
		if exact, possible := stockCountCoverage(counts, lot.evidence, lot.unit, lot.purchasedAt, lot.receivedAt); exact || possible {
			return ErrStockLotNeedsCountCheck
		}
		var at time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&at); err != nil {
			return err
		}
		at = at.UTC()
		var removed int64
		result, removed, err = apply(tx, id, lot, at, counts)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO stock_package_operations
			(account_id, operation_id, lot_id, fingerprint, response, removed_quantity_milli, applied_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, account, operation, id, fingerprint[:], result, removed, at)
		created = err == nil
		return err
	})
	if err != nil {
		var zero T
		return zero, false, err
	}
	return result, created, nil
}
