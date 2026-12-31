package nutrition

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

type RefineStockMeal struct {
	Revision        int64       `json:"revision"`
	ProductID       string      `json:"product_id"`
	Grams           *int        `json:"grams,omitempty"`
	StockDebit      *StockDebit `json:"stock_debit,omitempty"`
	ConsumedAt      *time.Time  `json:"consumed_at,omitempty"`
	CountID         *string     `json:"count_id,omitempty"`
	CountPosition   string      `json:"position,omitempty"`
	ReplaceExisting bool        `json:"replace_existing,omitempty"`
}

type RefinedStockMeal struct {
	Meal              Meal            `json:"meal"`
	StockDebit        StockDebitState `json:"stock_debit"`
	TimeCount         *StockCount     `json:"time_count,omitempty"`
	RequiresExactTime bool            `json:"requires_exact_time,omitempty"`
}

func normalizeStockMealRefinement(input RefineStockMeal) (RefineStockMeal, error) {
	productID, valid := canonicalUUID(input.ProductID)
	switch {
	case input.Revision < 1 || input.Revision == math.MaxInt64:
		return input, InvalidStockInput{Field: "revision"}
	case !valid:
		return input, InvalidStockInput{Field: "product_id"}
	case input.ReplaceExisting && input.StockDebit == nil:
		return input, InvalidStockInput{Field: "stock_debit"}
	case input.Grams != nil && (*input.Grams < 1 || *input.Grams > 100_000):
		return input, InvalidStockInput{Field: "grams"}
	}
	input.ProductID = productID
	if input.StockDebit != nil {
		debit := *input.StockDebit
		id, valid := canonicalUUID(debit.LotID)
		if !valid {
			return input, InvalidStockInput{Field: "stock_debit.lot_id"}
		}
		if err := debit.validate("stock_debit."); err != nil {
			return input, err
		}
		debit.LotID = id
		input.StockDebit = &debit
	}
	if input.ConsumedAt != nil {
		moment := *input.ConsumedAt
		if input.StockDebit == nil || input.CountID != nil || moment.IsZero() || moment.UTC().Year() < 1 || moment.UTC().Year() > 9999 {
			return input, InvalidStockInput{Field: "stock_debit.consumed_at"}
		}
		input.ConsumedAt = new(moment.UTC().Truncate(time.Microsecond))
	}
	if input.CountID != nil {
		id, valid := canonicalUUID(*input.CountID)
		if !valid || input.StockDebit == nil {
			return input, InvalidStockInput{Field: "stock_debit.count_id"}
		}
		input.CountID = &id
	}
	if (input.CountID == nil && input.CountPosition != "") ||
		(input.CountID != nil && input.CountPosition != "before" && input.CountPosition != "after") {
		return input, InvalidStockInput{Field: "stock_debit.position"}
	}
	return input, nil
}

func (s *Store) RefineStockMeal(ctx context.Context, account, operation, mealID string, input RefineStockMeal) (RefinedStockMeal, error) {
	id, valid := canonicalUUID(mealID)
	if !valid {
		return RefinedStockMeal{}, ErrNotFound
	}
	input, err := normalizeStockMealRefinement(input)
	if err != nil {
		return RefinedStockMeal{}, err
	}
	return applyMealOperation(ctx, s, account, operation, "refine_stock_meal/"+id, input, syncUpsert, nil,
		func(tx pgx.Tx) (RefinedStockMeal, error) {
			return refineStockMeal(ctx, tx, account, id, input)
		}, func(result RefinedStockMeal) Meal { return result.Meal })
}

func refineStockMeal(ctx context.Context, tx pgx.Tx, account, id string, input RefineStockMeal) (RefinedStockMeal, error) {
	current, err := readMeal(tx.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals
		WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL`, account, id))
	if err != nil {
		return RefinedStockMeal{}, err
	}
	if current.PreparedPortion != nil {
		return RefinedStockMeal{}, ErrPreparedPortionRequiresFraction
	}
	if current.Revision != input.Revision {
		return RefinedStockMeal{}, VersionConflict{Current: current}
	}
	var hasComponents bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM meal_component_stock WHERE account_id=$1 AND meal_id=$2)`,
		account, id).Scan(&hasComponents)
	if err != nil {
		return RefinedStockMeal{}, err
	}
	if hasComponents {
		return RefinedStockMeal{}, ErrStockDebitNotPending
	}
	sameProduct := current.ProductID != nil && *current.ProductID == input.ProductID
	if input.ReplaceExisting && current.ProductID == nil && current.CompositionVersionID != nil {
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM food_product_composition_versions
			WHERE account_id = $1 AND id = $2 AND product_id = $3)`,
			account, *current.CompositionVersionID, input.ProductID).Scan(&sameProduct)
		if err != nil {
			return RefinedStockMeal{}, err
		}
	}
	lot, err := mealSourceLot(ctx, tx, account, current.ID)
	if err != nil {
		return RefinedStockMeal{}, err
	}
	if lot != nil && (!sameProduct || input.StockDebit != nil && input.StockDebit.LotID != *lot) {
		return RefinedStockMeal{}, ErrStockProductMismatch
	}
	var source mealProductProtein
	if (input.ReplaceExisting || lot != nil) && sameProduct {
		source = mealProductProtein{versionID: current.CompositionVersionID, exact: current.ProteinMgPer100g, estimate: current.ProteinEstimate}
	} else {
		var provided *ProteinEstimate
		if sameProduct {
			provided = current.ProteinEstimate
		}
		source, err = readMealProductProtein(ctx, tx, account, input.ProductID, provided)
		if err != nil {
			return RefinedStockMeal{}, err
		}
	}
	var debit StockDebitState
	var question *stockTimingQuestion
	var replacementName *string
	if input.ReplaceExisting {
		var name string
		debit, name, err = replaceMealStockDebit(ctx, tx, account, current, input)
		if !sameProduct {
			replacementName = &name
		}
	} else {
		debit, question, err = refineMealDebit(ctx, tx, account, id, input, current.ConsumedAt)
	}
	if err != nil {
		return RefinedStockMeal{}, err
	}
	estimated, estimateURL := source.estimateFields()
	var household *HouseholdPortion
	if input.Grams == nil && current.HouseholdPortion != nil {
		density := source.exact
		if density == nil {
			density = estimated
		}
		household = new(estimateHouseholdPortion(current.HouseholdPortion.HouseholdPortionInput, density))
	}
	meal, err := readChangedMeal(ctx, tx, account, id, tx.QueryRow(ctx, `UPDATE meals SET
		product_id = $4, grams = COALESCE($5::integer, grams), household_portion = $6,
		composition_version_id = $7, protein_mg_per_100g = $8, protein_estimate_mg_per_100g = $9,
		protein_estimate_source_url = $10, name = COALESCE($11::text, name), revision = revision + 1
		WHERE account_id = $1 AND id = $2 AND revision = $3 AND deleted_at IS NULL
		RETURNING `+mealColumns, account, id, input.Revision, input.ProductID, input.Grams, household,
		source.versionID, source.exact, estimated, estimateURL, replacementName))
	if err != nil {
		return RefinedStockMeal{}, err
	}
	if input.Grams != nil && debit.Debit != nil {
		if input.StockDebit == nil {
			if err := correctLinkedStockPortion(ctx, tx, account, id, meal.Grams, true); err != nil {
				return RefinedStockMeal{}, err
			}
			record, err := readMealStockDebit(tx.QueryRow(ctx, mealStockDebitQuery, account, id))
			if err != nil {
				return RefinedStockMeal{}, err
			}
			debit = record.state()
		} else if input.StockDebit.QuantityUnit != "g" || input.StockDebit.QuantityMilli != int64(meal.Grams)*1000 {
			// An explicitly retained quantity can differ from the new meal weight.
			// That quantity is now independent of subsequent portion corrections.
			if err := setStockDebitFollowsPortion(ctx, tx, account, id, false); err != nil {
				return RefinedStockMeal{}, err
			}
		}
	}
	result := RefinedStockMeal{Meal: meal, StockDebit: debit}
	if question != nil {
		result.TimeCount = &question.count
		result.RequiresExactTime = question.requiresExactTime
	}
	return result, nil
}

func refineMealDebit(ctx context.Context, tx pgx.Tx, account, mealID string, input RefineStockMeal, mealTime *time.Time) (StockDebitState, *stockTimingQuestion, error) {
	record, err := readMealStockDebit(tx.QueryRow(ctx, mealStockDebitQuery, account, mealID))
	if err != nil {
		return StockDebitState{}, nil, err
	}
	if record.debit.LotID != "" {
		if input.StockDebit != nil && (*input.StockDebit != record.debit || input.ConsumedAt != nil || input.CountID != nil) {
			return StockDebitState{}, nil, ErrStockDebitAlreadyCompleted
		}
		_, err := readRefinementLot(ctx, tx, account, input.ProductID, record.debit.LotID)
		return record.state(), nil, err
	}
	if record.reason == "" {
		mealTime = nil
	}
	var question *stockTimingQuestion
	if record.reason == stockTimingUnknown {
		debit, savedQuestion, err := readStockTimingQuestion(ctx, tx, account, mealID)
		if err != nil {
			return StockDebitState{}, nil, err
		}
		question = &savedQuestion
		if input.StockDebit == nil {
			_, err := readRefinementLot(ctx, tx, account, input.ProductID, debit.LotID)
			return record.state(), question, err
		}
		if *input.StockDebit != debit {
			return StockDebitState{}, nil, InvalidStockInput{Field: "stock_debit"}
		}
		if input.CountID != nil && *input.CountID != question.count.ID {
			return StockDebitState{}, nil, InvalidStockInput{Field: "stock_debit.count_id"}
		}
	}
	if input.StockDebit == nil {
		return record.state(), nil, nil
	}

	debit := *input.StockDebit
	lot, err := readRefinementLot(ctx, tx, account, input.ProductID, debit.LotID)
	if err != nil {
		return StockDebitState{}, nil, err
	}
	if lot.unit != debit.QuantityUnit {
		return StockDebitState{}, nil, ErrStockUnitMismatch
	}
	if lot.remaining < debit.QuantityMilli {
		return StockDebitState{}, nil, ErrInsufficientStock
	}
	if mealTime != nil {
		if mealTime.Before(lot.purchasedAt) || (input.ConsumedAt != nil && !input.ConsumedAt.Equal(*mealTime)) {
			return StockDebitState{}, nil, InvalidStockInput{Field: "stock_debit.consumed_at"}
		}
		if input.CountID == nil {
			input.ConsumedAt = mealTime
		}
	}
	if input.ConsumedAt == nil && input.CountID == nil {
		if question == nil {
			question, err = affectedStockCount(ctx, tx, account, lot)
			if err != nil {
				return StockDebitState{}, nil, err
			}
		}
		if question != nil {
			_, err := tx.Exec(ctx, `INSERT INTO meal_pending_stock_debits
				(account_id, meal_id, reason, proposed_lot_id, proposed_quantity_milli, time_count_id)
				VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (account_id, meal_id) DO UPDATE SET
				reason = EXCLUDED.reason, proposed_lot_id = EXCLUDED.proposed_lot_id,
				proposed_quantity_milli = EXCLUDED.proposed_quantity_milli, time_count_id = EXCLUDED.time_count_id`,
				account, mealID, stockTimingUnknown, debit.LotID, debit.QuantityMilli, question.count.ID)
			return StockDebitState{Status: "pending", Reason: stockTimingUnknown}, question, err
		}
	}

	first, last, err := stockConsumptionBounds(ctx, tx, account, lot, input)
	if err != nil {
		return StockDebitState{}, nil, err
	}
	countID, position := input.CountID, input.CountPosition
	if mealTime != nil && input.CountID != nil {
		// Respect an explicitly chosen count only when it agrees with the
		// meal's already confirmed exact time.
		if mealTime.Before(first) || mealTime.After(last) ||
			(position == "after" && mealTime.Equal(first)) {
			return StockDebitState{}, nil, InvalidStockInput{Field: "stock_debit.position"}
		}
		first, last = *mealTime, *mealTime
	}
	if input.ConsumedAt != nil {
		countID, position, err = exactStockCountAnchor(ctx, tx, account, lot.evidence.lotName, lot.unit, lot.purchasedAt, first)
		if err != nil {
			return StockDebitState{}, nil, err
		}
	}
	if err := recordTimedStockDebit(ctx, tx, account, mealID, debit, first, last, countID, position); err != nil {
		return StockDebitState{}, nil, err
	}
	if question != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM meal_pending_stock_debits WHERE account_id = $1 AND meal_id = $2`, account, mealID); err != nil {
			return StockDebitState{}, nil, err
		}
	}
	return StockDebitState{Status: "completed", Debit: &debit}, nil, nil
}

// Preserve the count baseline even if the meal is later deleted. A point at
// the count is included in that count, and its exact bounds stay intact.
func exactStockCountAnchor(ctx context.Context, tx pgx.Tx, account, lotName, unit string, purchasedAt, consumedAt time.Time) (*string, string, error) {
	count, err := readStockCount(tx.QueryRow(ctx, latestStockCountQuery, account, stockCountNameKey(lotName), unit))
	if errors.Is(err, ErrStockCountNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if count.CountedAt.Before(purchasedAt) {
		return nil, "", nil
	}
	if consumedAt.After(count.CountedAt) {
		return &count.ID, "after", nil
	}
	return &count.ID, "before", nil
}

func recordTimedStockDebit(ctx context.Context, tx pgx.Tx, account, mealID string, debit StockDebit, first, last time.Time, countID *string, position string) error {
	if err := checkMealSourceLot(ctx, tx, account, mealID, debit.LotID); err != nil {
		return err
	}
	if _, err := debitStockLotForFood(ctx, tx, account, debit); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO meal_stock_debits
		(account_id, meal_id, lot_id, quantity_milli, spent_not_before, spent_not_after, time_count_id, count_position)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))`, account, mealID,
		debit.LotID, debit.QuantityMilli, first, last, countID, position)
	return err
}

type refinementLot struct {
	evidence    stockProductEvidence
	unit        string
	remaining   int64
	purchasedAt time.Time
}

func readRefinementLot(ctx context.Context, tx pgx.Tx, account, productID, lotID string) (refinementLot, error) {
	var lot refinementLot
	var linkedProduct *string
	product := &lot.evidence.product
	err := tx.QueryRow(ctx, `SELECT p.name, p.identity, COALESCE(i.name, l.manual_name), i.identity,
		COALESCE(l.manual_product_id, i.product_id)::text, l.quantity_unit,
		l.remaining_quantity_milli, COALESCE(r.purchased_at, l.manual_purchased_at)
		FROM inventory_lots l
		JOIN food_products p ON p.account_id = l.account_id AND p.id = $3
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		LEFT JOIN food_receipts r ON (r.account_id, r.id) = (l.account_id, l.receipt_id)
		WHERE l.account_id = $1 AND l.id = $2`, account, lotID, productID).Scan(
		&product.Name, &product.Identity, &lot.evidence.lotName, &lot.evidence.receiptIdentity,
		&linkedProduct, &lot.unit, &lot.remaining, &lot.purchasedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return refinementLot{}, ErrStockLotNotFound
	case err != nil:
		return refinementLot{}, err
	case linkedProduct == nil || *linkedProduct != productID:
		return refinementLot{}, ErrStockProductMismatch
	}
	return lot, nil
}

type stockTimingQuestion struct {
	count             StockCount
	requiresExactTime bool
}

func stockCountSameGroup(count StockCount, lotName, unit string) bool {
	return count.QuantityUnit == unit && stockCountNameKey(count.Name) == stockCountNameKey(lotName)
}

func readStockTimingQuestion(ctx context.Context, tx pgx.Tx, account, mealID string) (StockDebit, stockTimingQuestion, error) {
	var debit StockDebit
	var count StockCount
	var lotName string
	err := tx.QueryRow(ctx, `SELECT p.proposed_lot_id::text, p.proposed_quantity_milli, l.quantity_unit,
		c.id::text, c.name, c.quantity_milli, c.quantity_unit, c.counted_at, COALESCE(i.name, l.manual_name)
		FROM meal_pending_stock_debits p
		JOIN inventory_lots l ON (l.account_id, l.id) = (p.account_id, p.proposed_lot_id)
		JOIN inventory_counts c ON (c.account_id, c.id) = (p.account_id, p.time_count_id)
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		WHERE p.account_id = $1 AND p.meal_id = $2`, account, mealID).Scan(
		&debit.LotID, &debit.QuantityMilli, &debit.QuantityUnit, &count.ID, &count.Name,
		&count.QuantityMilli, &count.QuantityUnit, &count.CountedAt, &lotName)
	count.CountedAt = count.CountedAt.UTC()
	return debit, stockTimingQuestion{count: count, requiresExactTime: !stockCountSameGroup(count, lotName, debit.QuantityUnit)}, err
}

func affectedStockCount(ctx context.Context, tx pgx.Tx, account string, lot refinementLot) (*stockTimingQuestion, error) {
	counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
	if err != nil {
		return nil, err
	}
	key := stockCountNameKey(lot.evidence.lotName)
	var possible *stockTimingQuestion
	for _, row := range counts {
		if row.count.CountedAt.Before(lot.purchasedAt) {
			continue
		}
		row.count.CountedAt = row.count.CountedAt.UTC()
		if stockCountSameGroup(row.count, lot.evidence.lotName, lot.unit) {
			return &stockTimingQuestion{count: row.count}, nil
		}
		if (row.key == key || len(row.query.terms) != 0 && lot.evidence.matches(row.query)) &&
			(possible == nil || row.count.CountedAt.After(possible.count.CountedAt)) {
			possible = &stockTimingQuestion{count: row.count, requiresExactTime: true}
		}
	}
	return possible, nil
}

func stockConsumptionBounds(ctx context.Context, tx pgx.Tx, account string, lot refinementLot, input RefineStockMeal) (first, last time.Time, err error) {
	first = lot.purchasedAt
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&last); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if input.ConsumedAt != nil {
		if input.ConsumedAt.Before(first) || input.ConsumedAt.After(last) {
			return time.Time{}, time.Time{}, InvalidStockInput{Field: "stock_debit.consumed_at"}
		}
		return *input.ConsumedAt, *input.ConsumedAt, nil
	}
	if input.CountID == nil {
		return first, last, nil
	}
	count, err := readStockCount(tx.QueryRow(ctx, `SELECT `+stockCountColumns+` FROM inventory_counts
		WHERE account_id = $1 AND id = $2`, account, *input.CountID))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if !stockCountSameGroup(count, lot.evidence.lotName, lot.unit) ||
		count.CountedAt.Before(first) || count.CountedAt.After(last) {
		return time.Time{}, time.Time{}, InvalidStockInput{Field: "stock_debit.count_id"}
	}
	// A count-derived endpoint is strict on its selected side.
	if input.CountPosition == "before" {
		last = count.CountedAt
	} else {
		first = count.CountedAt
	}
	if !first.Before(last) {
		return time.Time{}, time.Time{}, InvalidStockInput{Field: "stock_debit.position"}
	}
	return first, last, nil
}
