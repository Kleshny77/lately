package nutrition

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type StockBalanceExplanation struct {
	Status               string                 `json:"status"`
	Name                 string                 `json:"name"`
	QuantityUnit         string                 `json:"quantity_unit"`
	MinQuantityMilli     *string                `json:"min_quantity_milli,omitempty"`
	MaxQuantityMilli     *string                `json:"max_quantity_milli,omitempty"`
	RecipeAvailableMilli *string                `json:"recipe_available_milli,omitempty"`
	LastCount            *CurrentStockCount     `json:"last_count,omitempty"`
	Movements            []StockBalanceMovement `json:"movements"`
	LowerClampedAtZero   bool                   `json:"lower_clamped_at_zero,omitempty"`
	PendingTimingCount   int64                  `json:"pending_timing_count,omitempty"`
}

type StockBalanceMovement struct {
	Kind          string `json:"kind"`
	MinDeltaMilli string `json:"min_delta_milli"`
	MaxDeltaMilli string `json:"max_delta_milli"`
}

const (
	movementTrackedLotBalances = "tracked_lot_balances"
	movementNewLotBalances     = "post_count_new_lot_balances"
	movementMealDebit          = "meal_debit"
	movementStockAdjustment    = "stock_adjustment"
	movementPreparation        = "preparation"
	movementPossibleMealDebit  = "possible_meal_debit"
	movementAmbiguousLateLot   = "ambiguous_late_lot"
)

var inventoryMovementOrder = [...]string{
	movementTrackedLotBalances, movementNewLotBalances, movementMealDebit, movementStockAdjustment,
	movementPreparation, movementPossibleMealDebit, movementAmbiguousLateLot,
}

type inventoryExplanation struct {
	deltas             map[string]*inventoryDelta
	lowerClampedAtZero bool
	pendingTimingCount int64
}

type inventoryDelta struct {
	lower, upper big.Int
}

type inventoryBalance struct {
	inventoryDelta
	explanation *inventoryExplanation
}

func (b *inventoryBalance) apply(kind string, lower, upper *big.Int) {
	b.lower.Add(&b.lower, lower)
	b.upper.Add(&b.upper, upper)
	if b.explanation == nil || (lower.Sign() == 0 && upper.Sign() == 0) {
		return
	}
	delta := b.explanation.deltas[kind]
	if delta == nil {
		delta = &inventoryDelta{}
		b.explanation.deltas[kind] = delta
	}
	delta.lower.Add(&delta.lower, lower)
	delta.upper.Add(&delta.upper, upper)
}

type inventoryDebits struct {
	possibleMeal, meal, adjustment, preparation string
}

func (b *inventoryBalance) applyDebits(debits inventoryDebits, lateUnanchored bool, remaining int64) (bool, error) {
	var zero, uncertainLower big.Int
	changed := lateUnanchored
	for _, debit := range [...]struct {
		kind, quantity string
	}{
		{movementPossibleMealDebit, debits.possibleMeal},
		{movementMealDebit, debits.meal},
		{movementStockAdjustment, debits.adjustment},
		{movementPreparation, debits.preparation},
	} {
		var delta big.Int
		if _, ok := delta.SetString(debit.quantity, 10); !ok {
			return false, errors.New("invalid stock debit total")
		}
		delta.Neg(&delta)
		changed = changed || delta.Sign() != 0
		switch {
		case debit.kind == movementPossibleMealDebit:
			b.apply(debit.kind, &delta, &zero)
		case lateUnanchored:
			uncertainLower.Add(&uncertainLower, &delta)
		default:
			b.apply(debit.kind, &delta, &delta)
		}
	}
	if lateUnanchored {
		b.apply(movementAmbiguousLateLot, &uncertainLower, big.NewInt(remaining))
	}
	return changed, nil
}

func (s *Store) ExplainCurrentStock(ctx context.Context, account, name, unit string) (StockBalanceExplanation, error) {
	details := inventoryExplanation{deltas: make(map[string]*inventoryDelta)}
	stock, err := s.calculateCurrentInventory(ctx, account, name, unit, time.Now(), &details)
	if err != nil {
		return StockBalanceExplanation{}, err
	}
	result := StockBalanceExplanation{
		Status: stock.Status, Name: stock.Name, QuantityUnit: stock.QuantityUnit,
		MinQuantityMilli:     inventoryQuantityString(stock.MinQuantityMilli),
		MaxQuantityMilli:     inventoryQuantityString(stock.MaxQuantityMilli),
		RecipeAvailableMilli: inventoryQuantityString(stock.RecipeAvailableMilli),
		LowerClampedAtZero:   details.lowerClampedAtZero, PendingTimingCount: details.pendingTimingCount,
		Movements: make([]StockBalanceMovement, 0, len(details.deltas)),
	}
	if stock.LastCount != nil {
		result.LastCount = new(StockCountObservation(*stock.LastCount))
	}
	for _, kind := range inventoryMovementOrder {
		if delta := details.deltas[kind]; delta != nil {
			result.Movements = append(result.Movements, StockBalanceMovement{
				Kind: kind, MinDeltaMilli: delta.lower.String(), MaxDeltaMilli: delta.upper.String(),
			})
		}
	}
	return result, nil
}

func inventoryQuantityString(quantity *int64) *string {
	if quantity == nil {
		return nil
	}
	return new(strconv.FormatInt(*quantity, 10))
}

func (e *inventoryExplanation) readPendingTiming(ctx context.Context, tx pgx.Tx, account, key, unit string) error {
	rows, err := tx.Query(ctx, `SELECT COALESCE(i.name, l.manual_name), count(*)
	FROM meal_pending_stock_debits p
	JOIN meals m ON (m.account_id, m.id) = (p.account_id, p.meal_id)
	JOIN inventory_lots l ON (l.account_id, l.id) = (p.account_id, p.proposed_lot_id)
	LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
	WHERE p.account_id = $1 AND l.quantity_unit = $2 AND p.reason = $3 AND m.deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM meal_stock_debits d
			WHERE d.account_id = p.account_id AND d.meal_id = p.meal_id AND d.restored_at IS NULL)
	GROUP BY COALESCE(i.name, l.manual_name)`, account, unit, stockTimingUnknown)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var count int64
		if err := rows.Scan(&name, &count); err != nil {
			return err
		}
		if stockCountNameKey(name) == key {
			e.pendingTimingCount += count
		}
	}
	return rows.Err()
}
