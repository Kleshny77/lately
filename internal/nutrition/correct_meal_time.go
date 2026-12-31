package nutrition

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

type CorrectMealTime struct {
	Revision   int64     `json:"revision"`
	ConsumedAt time.Time `json:"consumed_at"`
}

func (s *Store) CorrectMealTime(ctx context.Context, account, operation, mealID string, input CorrectMealTime) (ComponentStockMeal, error) {
	id, ok := canonicalUUID(mealID)
	if !ok {
		return ComponentStockMeal{}, ErrNotFound
	}
	if input.Revision < 1 || input.Revision == math.MaxInt64 {
		return ComponentStockMeal{}, InvalidStockInput{Field: "revision"}
	}
	date := input.ConsumedAt.Format(time.DateOnly)
	at, err := NormalizeMealConsumedAt(&input.ConsumedAt)
	if err != nil {
		return ComponentStockMeal{}, err
	}
	input.ConsumedAt = *at
	fingerprint := struct {
		CorrectMealTime
		Date string `json:"date"`
	}{input, date}
	return applyMealOperation(ctx, s, account, operation, "correct_meal_time/"+id, fingerprint, syncUpsert, nil,
		func(tx pgx.Tx) (ComponentStockMeal, error) {
			before, err := readMeal(tx.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL`, account, id))
			if err != nil {
				return ComponentStockMeal{}, err
			}
			meal, err := readChangedMeal(ctx, tx, account, id, tx.QueryRow(ctx, `UPDATE meals SET consumed_at=$4,
				event_date=$5::text::date, revision=revision+1
				WHERE account_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL RETURNING `+mealColumns,
				account, id, input.Revision, at, date))
			if err != nil {
				return ComponentStockMeal{}, err
			}
			counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
			if err != nil {
				return ComponentStockMeal{}, err
			}
			direct, err := s.correctDirectDebitTime(ctx, tx, account, meal, before.ConsumedAt, counts)
			if err != nil {
				return ComponentStockMeal{}, err
			}
			components, err := s.correctComponentDebitTimes(ctx, tx, account, meal, before.ConsumedAt, counts)
			if direct != nil {
				components = append(components, *direct)
			}
			return ComponentStockMeal{Meal: meal, Components: components}, err
		}, func(result ComponentStockMeal) Meal { return result.Meal })
}

type mealTimeLot struct {
	id, unit            string
	evidence            stockProductEvidence
	remaining           int64
	purchased, received time.Time
	finished            *time.Time
	expiry              *string
}

const mealTimeLotColumns = `l.id::text, l.quantity_unit, l.remaining_quantity_milli, ` + stockLotEvidenceColumns +
	`, ` + stockLotPurchaseTime + `, l.received_at, l.finished_at, l.expires_on::text`

func scanMealTimeLot(row pgx.Row) (mealTimeLot, error) {
	var lot mealTimeLot
	p := &lot.evidence.product
	err := row.Scan(&lot.id, &lot.unit, &lot.remaining, &p.ID, &p.Name, &p.Identity, &lot.evidence.lotName,
		&lot.evidence.receiptIdentity, &lot.purchased, &lot.received, &lot.finished, &lot.expiry)
	return lot, err
}

func readMealTimeLot(ctx context.Context, tx pgx.Tx, account, id string) (mealTimeLot, error) {
	return scanMealTimeLot(tx.QueryRow(ctx, `SELECT `+mealTimeLotColumns+` `+stockLotEvidenceSources+
		` WHERE l.account_id=$1 AND l.id=$2 FOR UPDATE OF l`, account, id))
}

func (s *Store) mealTimeLotEligible(ctx context.Context, tx pgx.Tx, account string, lot mealTimeLot, at time.Time,
	counts []stockCountEvidence) (bool, error) {
	if lot.finished != nil || lot.purchased.After(at) || stockExpiryStatus(lot.expiry, s.inventoryDay(at)) == "expired" {
		return false, nil
	}
	if exact, possible := stockAvailabilityCountCoverage(counts, lot.evidence, lot.unit, lot.purchased, lot.received); exact || possible {
		return false, nil
	}
	if err := checkReceiptPackageForDebit(ctx, tx, account, lot.id); err != nil {
		if errors.Is(err, ErrStockProductMismatch) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Preserve a previously attributed debit when correcting its time does not
// cross a closure or physical count. An older physical count does not establish
// which lot was consumed and cannot authorize a fresh allocation.
func (s *Store) existingMealTimeDebitEligible(ctx context.Context, tx pgx.Tx, account string, lot mealTimeLot,
	oldAt *time.Time, at time.Time, counts []stockCountEvidence) (bool, error) {
	if lot.purchased.After(at) || stockExpiryStatus(lot.expiry, s.inventoryDay(at)) == "expired" {
		return false, nil
	}
	if lot.finished != nil && (oldAt == nil || oldAt.After(*lot.finished) || at.After(*lot.finished)) {
		return false, nil
	}
	for i := range counts {
		count := counts[i].count.CountedAt
		if exact, possible := stockAvailabilityCountCoverage(counts[i:i+1], lot.evidence, lot.unit, lot.purchased, lot.received); exact || possible {
			if oldAt == nil || oldAt.After(count) != at.After(count) {
				return false, nil
			}
		}
	}
	if err := checkReceiptPackageForDebit(ctx, tx, account, lot.id); err != nil {
		if errors.Is(err, ErrStockProductMismatch) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Compare package evidence using the exact product card as a fallback for
// fields absent on an individual receipt. Explicit contradictory evidence is
// not interchangeable with an unidentified package.
func mealTimeIdentity(evidence stockProductEvidence) (ProductIdentity, bool) {
	var identity ProductIdentity
	if card := evidence.product.Identity; card != nil {
		identity = *card
	}
	if receipt := evidence.receiptIdentity; receipt != nil {
		if receipt.GTIN != "" {
			if identity.GTIN != "" && identity.GTIN != receipt.GTIN {
				return identity, false
			}
			identity.GTIN = receipt.GTIN
		}
		if receipt.Variant != nil {
			if identity.Variant != nil && *variantKey(identity.Variant) != *variantKey(receipt.Variant) {
				return identity, false
			}
			identity.Variant = receipt.Variant
		}
	}
	return identity, true
}

func sameMealTimeIdentity(a, b stockProductEvidence) bool {
	ai, validA := mealTimeIdentity(a)
	bi, validB := mealTimeIdentity(b)
	if !validA || !validB || ai.GTIN != bi.GTIN {
		return false
	}
	av, bv := variantKey(ai.Variant), variantKey(bi.Variant)
	if av == nil || bv == nil {
		return av == nil && bv == nil
	}
	return *av == *bv
}

// The originally chosen lot is already evidence of identity. Replacing it
// requires a unique eligible lot linked to the very same product card and
// compatible receipt package evidence.
func (s *Store) replacementMealTimeDebit(ctx context.Context, tx pgx.Tx, account string, old mealTimeLot,
	debit StockDebit, at time.Time, counts []stockCountEvidence) (*StockDebit, error) {
	if old.evidence.product.ID == "" {
		return nil, nil
	}
	if err := checkReceiptPackageForDebit(ctx, tx, account, old.id); err != nil {
		if errors.Is(err, ErrStockProductMismatch) {
			return nil, nil
		}
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+mealTimeLotColumns+` `+stockLotEvidenceSources+
		` WHERE l.account_id=$1 AND p.id=$2 AND l.quantity_unit=$3 AND l.remaining_quantity_milli >= $4
		 AND l.finished_at IS NULL AND `+stockLotPurchaseTime+` <= $5 AND l.received_at <= transaction_timestamp()
		 FOR UPDATE OF l`, account, old.evidence.product.ID, debit.QuantityUnit, debit.QuantityMilli, at)
	if err != nil {
		return nil, err
	}
	lots, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mealTimeLot, error) { return scanMealTimeLot(row) })
	if err != nil {
		return nil, err
	}
	var result *StockDebit
	for _, lot := range lots {
		if !sameMealTimeIdentity(old.evidence, lot.evidence) {
			continue
		}
		eligible, err := s.mealTimeLotEligible(ctx, tx, account, lot, at, counts)
		if err != nil {
			return nil, err
		}
		if !eligible {
			continue
		}
		if result != nil {
			return nil, nil
		}
		candidate := debit
		candidate.LotID = lot.id
		result = &candidate
	}
	return result, nil
}

func (s *Store) correctDirectDebitTime(ctx context.Context, tx pgx.Tx, account string, meal Meal,
	oldAt *time.Time, counts []stockCountEvidence) (*ComponentStockResult, error) {
	record, err := readMealStockDebit(tx.QueryRow(ctx, mealStockDebitQuery, account, meal.ID))
	if err != nil {
		return nil, err
	}
	result := ComponentStockResult{Name: meal.Name, Status: ComponentStockPending, Reason: ComponentStockNeedsCheck}
	if record.debit.LotID == "" {
		if record.reason == "" {
			return nil, nil
		}
		return &result, nil
	}
	debit := record.debit
	result.RequestedDebit = &debit
	lot, err := readMealTimeLot(ctx, tx, account, debit.LotID)
	if err != nil {
		return nil, err
	}
	previous, err := readPreviousStockDebit(ctx, tx, account, meal.ID)
	if err != nil {
		return nil, err
	}
	at := *meal.ConsumedAt
	if exact := previous.exactTime(); exact != nil {
		oldAt = exact
	} else if previous.first == nil && oldAt != nil && !oldAt.Before(lot.purchased) {
		// Older direct debits had no bounds even when the meal itself had
		// a timestamp. Preserve that known time for count reconciliation
		// before retiring or updating the debit.
		if _, err := tx.Exec(ctx, `UPDATE meal_stock_debits SET spent_not_before=$3, spent_not_after=$3
			WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, account, meal.ID, oldAt); err != nil {
			return nil, err
		}
		previous.first, previous.last = oldAt, oldAt
	}
	eligible, err := s.existingMealTimeDebitEligible(ctx, tx, account, lot, oldAt, at, counts)
	if err != nil {
		return nil, err
	}
	if eligible {
		if err := preservePreviousCount(ctx, tx, account, meal.ID, previous); err != nil {
			return nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE meal_stock_debits SET spent_not_before=$3, spent_not_after=$3
			WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, account, meal.ID, at)
		result.Status, result.Reason, result.Debit, result.RequestedDebit = ComponentStockCompleted, "", &debit, nil
		return &result, err
	}
	if err := preservePreviousCount(ctx, tx, account, meal.ID, previous); err != nil {
		return nil, err
	}
	if err := restoreStockDebit(ctx, tx, account, meal.ID); err != nil {
		return nil, err
	}
	replacement, err := s.replacementMealTimeDebit(ctx, tx, account, lot, debit, at, counts)
	if err != nil {
		return nil, err
	}
	if replacement != nil {
		if err := recordTimedStockDebit(ctx, tx, account, meal.ID, *replacement, at, at, nil, ""); err != nil {
			return nil, err
		}
		if previous.followsPortion {
			if err := setStockDebitFollowsPortion(ctx, tx, account, meal.ID, true); err != nil {
				return nil, err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM meal_pending_stock_debits WHERE account_id=$1 AND meal_id=$2`, account, meal.ID)
		result.Status, result.Reason, result.Debit, result.RequestedDebit = ComponentStockCompleted, "", replacement, nil
		return &result, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO meal_pending_stock_debits (account_id, meal_id, reason) VALUES ($1,$2,'lot_unknown')
		ON CONFLICT (account_id, meal_id) DO UPDATE SET reason='lot_unknown', proposed_lot_id=NULL,
		proposed_quantity_milli=NULL, time_count_id=NULL`, account, meal.ID)
	return &result, err
}

// Preserve the retired component movement in the existing historical debit
// ledger before reusing its position. A finished lot's earlier movement is
// still required when calculating a physical count, and a late registered
// lot can already have been covered by a later physical count.
func archiveComponentDebit(ctx context.Context, tx pgx.Tx, account, mealID string, position int,
	lot mealTimeLot, last time.Time) error {
	var countID *string
	count, err := readStockCount(tx.QueryRow(ctx, latestStockCountQuery, account, stockCountNameKey(lot.evidence.lotName), lot.unit))
	switch {
	case errors.Is(err, ErrStockCountNotFound):
	case err != nil:
		return err
	case !last.After(count.CountedAt) && lot.received.After(count.CountedAt) && !lot.purchased.After(count.CountedAt):
		countID = &count.ID
	}
	tag, err := tx.Exec(ctx, `INSERT INTO meal_stock_debits (account_id, meal_id, lot_id, quantity_milli,
		debited_at, spent_not_before, spent_not_after, time_count_id, count_position, restored_at)
		SELECT account_id, meal_id, lot_id, quantity_milli, debited_at, spent_not_before, spent_not_after,
			$4::uuid, CASE WHEN $4::uuid IS NOT NULL THEN 'before' END, statement_timestamp()
		FROM meal_component_stock
		WHERE account_id=$1 AND meal_id=$2 AND position=$3 AND lot_id IS NOT NULL AND restored_at IS NULL`,
		account, mealID, position, countID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("component stock movement could not be archived")
	}
	return nil
}

func (s *Store) correctComponentDebitTimes(ctx context.Context, tx pgx.Tx, account string, meal Meal,
	oldAt *time.Time, counts []stockCountEvidence) ([]ComponentStockResult, error) {
	type component struct {
		position    int
		name        string
		requested   *StockDebit
		reason      string
		lotID       *string
		quantity    *int64
		first, last *time.Time
	}
	rows, err := tx.Query(ctx, `SELECT position, name, requested_debit, COALESCE(pending_reason,''), lot_id::text, quantity_milli, spent_not_before, spent_not_after
		FROM meal_component_stock WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL ORDER BY position`, account, meal.ID)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (component, error) {
		var item component
		err := row.Scan(&item.position, &item.name, &item.requested, &item.reason, &item.lotID, &item.quantity, &item.first, &item.last)
		return item, err
	})
	if err != nil {
		return nil, err
	}
	results := make([]ComponentStockResult, 0, len(items))
	at := *meal.ConsumedAt
	for _, item := range items {
		result := ComponentStockResult{Name: item.name, Status: ComponentStockPending,
			Reason: ComponentStockReason(item.reason), RequestedDebit: item.requested}
		if item.lotID == nil {
			results = append(results, result)
			continue
		}
		lot, err := readMealTimeLot(ctx, tx, account, *item.lotID)
		if err != nil {
			return nil, err
		}
		debit := StockDebit{LotID: lot.id, QuantityMilli: *item.quantity, QuantityUnit: lot.unit}
		previousAt := oldAt
		if item.first != nil && item.last != nil && item.first.Equal(*item.last) {
			previousAt = item.first
		}
		eligible, err := s.existingMealTimeDebitEligible(ctx, tx, account, lot, previousAt, at, counts)
		if err != nil {
			return nil, err
		}
		replacement := &debit
		if !eligible {
			if err := archiveComponentDebit(ctx, tx, account, meal.ID, item.position, lot, *item.last); err != nil {
				return nil, err
			}
			if err := restoreLotQuantity(ctx, tx, account, lot.id, debit.QuantityMilli); err != nil {
				return nil, err
			}
			replacement, err = s.replacementMealTimeDebit(ctx, tx, account, lot, debit, at, counts)
			if err != nil {
				return nil, err
			}
			if replacement != nil {
				if _, err := debitStockLotForFood(ctx, tx, account, *replacement); err != nil {
					return nil, err
				}
			}
		}
		if replacement == nil {
			result.Reason = ComponentStockNeedsCheck
			result.RequestedDebit = &debit
			_, err = tx.Exec(ctx, `UPDATE meal_component_stock SET pending_reason='stock_needs_check', lot_id=NULL,
				quantity_milli=NULL, spent_not_before=NULL, spent_not_after=NULL, requested_debit=$4
				WHERE account_id=$1 AND meal_id=$2 AND position=$3`, account, meal.ID, item.position, debit)
		} else {
			result.Status, result.Reason, result.Debit, result.RequestedDebit = ComponentStockCompleted, "", replacement, nil
			_, err = tx.Exec(ctx, `UPDATE meal_component_stock SET lot_id=$4, spent_not_before=$5, spent_not_after=$5
				WHERE account_id=$1 AND meal_id=$2 AND position=$3`, account, meal.ID, item.position, replacement.LotID, at)
		}
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}
