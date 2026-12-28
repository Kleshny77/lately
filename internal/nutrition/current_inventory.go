package nutrition

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type CurrentInventory struct {
	Status               string      `json:"status"`
	Name                 string      `json:"name"`
	QuantityUnit         string      `json:"quantity_unit"`
	MinQuantityMilli     *int64      `json:"min_quantity_milli,omitempty"`
	MaxQuantityMilli     *int64      `json:"max_quantity_milli,omitempty"`
	RecipeAvailableMilli *int64      `json:"recipe_available_milli,omitempty"`
	LastCount            *StockCount `json:"last_count,omitempty"`
}

// Group debits in PostgreSQL so a lot contributes one row regardless of the size of its history.
// The aggregates are numeric rather than bigint, so intermediate sums do not overflow.
// A lot confirmed finished stays empty even if an earlier meal is corrected or deleted.
// Keep those earlier debits in the balance used with historical counts.
const inventoryLotsQuery = `WITH lots AS (
	SELECT l.id, COALESCE(i.name, l.manual_name) AS name, ` + stockLotPurchaseTime + ` AS purchased_at,
		l.received_at, l.remaining_quantity_milli, l.expires_on, l.finished_at,
		COALESCE(p.name, '') AS product_name, p.identity AS product_identity, i.identity AS receipt_identity
	` + stockLotEvidenceSources + `
	WHERE l.account_id = $1 AND l.quantity_unit = $2
), meal_debits AS (
	SELECT d.lot_id,
		sum(d.quantity_milli) FILTER (WHERE d.is_active AND d.latest_spent_at > $3::timestamptz AND
			(d.spent_not_before IS NULL OR NOT d.definitely_after_count)) AS possible_quantity,
		sum(d.quantity_milli) FILTER (WHERE d.is_active AND d.latest_spent_at > $3::timestamptz
			AND d.definitely_after_count) AS exact_quantity,
		bool_or(d.count_covers_lot) AS count_covers_lot
	FROM lots l
	JOIN LATERAL (
		SELECT d.lot_id, d.quantity_milli, d.spent_not_before, (d.restored_at IS NULL OR d.restored_at > l.finished_at) AS is_active,
			COALESCE(d.spent_not_after, d.debited_at) AS latest_spent_at,
			d.spent_not_before > $3::timestamptz OR
				(d.spent_not_before = $3::timestamptz AND d.count_position IS NOT DISTINCT FROM 'after'
					AND anchor.counted_at = $3::timestamptz) AS definitely_after_count,
			anchor.counted_at <= $3::timestamptz OR
				((d.restored_at IS NULL OR d.restored_at > l.finished_at) AND d.spent_not_after <= $3::timestamptz) AS count_covers_lot
		FROM meal_stock_debits d
		LEFT JOIN inventory_counts anchor ON (anchor.account_id, anchor.id) = (d.account_id, d.time_count_id)
		WHERE $3::timestamptz IS NOT NULL AND d.account_id = $1 AND d.lot_id = l.id
			AND (d.restored_at IS NULL OR d.restored_at > l.finished_at OR d.time_count_id IS NOT NULL)
			AND (d.spent_not_after IS NOT NULL OR d.debited_at > $3::timestamptz)
		UNION ALL
		SELECT c.lot_id, c.quantity_milli, c.spent_not_before, true, c.spent_not_after,
			c.spent_not_before > $3::timestamptz, c.spent_not_after <= $3::timestamptz
		FROM meal_component_stock c
		WHERE $3::timestamptz IS NOT NULL AND c.account_id = $1 AND c.lot_id = l.id
			AND (c.restored_at IS NULL OR c.restored_at > l.finished_at)
	) d ON true
	GROUP BY d.lot_id
), adjustments AS (
	SELECT movements.lot_id, sum(movements.quantity_milli) AS quantity
	FROM (
		SELECT a.lot_id, a.quantity_milli
		FROM inventory_lot_adjustments a JOIN lots l ON l.id = a.lot_id
		WHERE a.account_id = $1 AND a.adjusted_at > $3::timestamptz
		UNION ALL
		SELECT p.lot_id, p.removed_quantity_milli
		FROM stock_package_operations p JOIN lots l ON l.id = p.lot_id
		WHERE p.account_id = $1 AND p.applied_at > $3::timestamptz
	) movements
	GROUP BY movements.lot_id
), preparations AS (
	SELECT i.lot_id, sum(i.quantity_milli) AS quantity
	FROM prepared_batch_ingredients i
	JOIN prepared_batches b ON (b.account_id, b.id) = (i.account_id, i.batch_id)
	JOIN lots l ON l.id = i.lot_id
	WHERE i.account_id = $1 AND b.prepared_at > $3::timestamptz
	GROUP BY i.lot_id
)
SELECT l.name, l.purchased_at, l.received_at, l.remaining_quantity_milli, l.product_name, l.product_identity, l.receipt_identity,
	COALESCE(l.expires_on < $4::text::date, false),
	COALESCE(d.count_covers_lot, false), COALESCE(d.possible_quantity, 0)::text,
	COALESCE(d.exact_quantity, 0)::text, COALESCE(a.quantity, 0)::text, COALESCE(p.quantity, 0)::text
FROM lots l
LEFT JOIN meal_debits d ON d.lot_id = l.id
LEFT JOIN adjustments a ON a.lot_id = l.id
LEFT JOIN preparations p ON p.lot_id = l.id`

func (s *Store) CurrentInventory(ctx context.Context, account, rawName, unit string) (CurrentInventory, error) {
	return s.currentInventory(ctx, account, rawName, unit, time.Now())
}

func (s *Store) currentInventory(ctx context.Context, account, rawName, unit string, at time.Time) (CurrentInventory, error) {
	return s.calculateCurrentInventory(ctx, account, rawName, unit, at, nil)
}

func (s *Store) calculateCurrentInventory(ctx context.Context, account, rawName, unit string, at time.Time, details *inventoryExplanation) (CurrentInventory, error) {
	name, key, err := stockCountName(rawName)
	if err != nil {
		return CurrentInventory{}, err
	}
	if !validProductUnit(unit) {
		return CurrentInventory{}, InvalidStockInput{Field: "quantity_unit"}
	}

	result := CurrentInventory{Status: "unknown", Name: name, QuantityUnit: unit}
	day := s.inventoryDay(at)
	// Read the count and all movements from the same snapshot, including concurrent restorations.
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var countedAt *time.Time
		var expiredAdditions, eligibleAfterCount big.Int
		balance := inventoryBalance{explanation: details}
		lower, upper := &balance.lower, &balance.upper
		count, err := readStockCount(tx.QueryRow(ctx, latestStockCountQuery, account, key, unit))
		switch {
		case err == nil:
			result.LastCount = &count
			countedAt = &count.CountedAt
			lower.SetInt64(count.QuantityMilli)
			upper.SetInt64(count.QuantityMilli)
		case !errors.Is(err, ErrStockCountNotFound):
			return err
		}
		counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
		if err != nil {
			return err
		}
		if countedAt != nil {
			replaced, err := countSupersededByGroup(ctx, tx, account, count, counts)
			if err != nil {
				return err
			}
			if replaced {
				// The newer group count replaces the old per-variant baseline
				// without assigning any of its quantity to this variant.
				countedAt, result.LastCount = nil, nil
				lower.SetInt64(0)
				upper.SetInt64(0)
			}
		}
		rows, err := tx.Query(ctx, inventoryLotsQuery, account, unit, countedAt, day)
		if err != nil {
			return err
		}
		defer rows.Close()

		hasLot, adjusted, unattributed := false, false, false
		for rows.Next() {
			var evidence stockProductEvidence
			var debits inventoryDebits
			var purchasedAt, receivedAt time.Time
			var remaining int64
			var expired, countCoversLot bool
			if err := rows.Scan(&evidence.lotName, &purchasedAt, &receivedAt, &remaining,
				&evidence.product.Name, &evidence.product.Identity, &evidence.receiptIdentity, &expired, &countCoversLot,
				&debits.possibleMeal, &debits.meal, &debits.adjustment, &debits.preparation); err != nil {
				return err
			}
			if stockCountNameKey(evidence.lotName) != key {
				continue
			}
			hasLot = true
			if remaining > 0 && stockIdentityConflict(evidence) {
				unattributed = true
				continue
			}
			switch {
			case countedAt == nil:
				if group := latestBroaderCount(counts, evidence, unit, purchasedAt, receivedAt); group != nil {
					unattributed = unattributed || group.QuantityMilli > 0 || receivedAt.After(group.CountedAt)
					continue
				}
				quantity := big.NewInt(remaining)
				balance.apply(movementTrackedLotBalances, quantity, quantity)
				if expired {
					expiredAdditions.Add(&expiredAdditions, quantity)
				}
			case receivedAt.After(*countedAt) && purchasedAt.After(*countedAt):
				quantity := big.NewInt(remaining)
				balance.apply(movementNewLotBalances, quantity, quantity)
				if expired {
					expiredAdditions.Add(&expiredAdditions, quantity)
				} else {
					eligibleAfterCount.Add(&eligibleAfterCount, quantity)
				}
				adjusted = true
			default:
				// A lot recorded late may already have contributed to the count.
				lateUnanchored := receivedAt.After(*countedAt) && !countCoversLot
				changed, err := balance.applyDebits(debits, lateUnanchored, remaining)
				if err != nil {
					return err
				}
				adjusted = adjusted || changed
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if details != nil {
			if err := details.readPendingTiming(ctx, tx, account, key, unit); err != nil {
				return err
			}
		}
		if unattributed {
			// A broader observation cannot establish this variant's balance.
			// The separate lot resolver still reports proven new arrivals.
			return nil
		}
		if countedAt == nil && !hasLot {
			return nil
		}
		if lower.Sign() < 0 {
			if details != nil {
				details.lowerClampedAtZero = true
			}
			lower.SetInt64(0)
		}
		if upper.Sign() < 0 || !upper.IsInt64() || !lower.IsInt64() {
			return nil
		}
		minimum, maximum := lower.Int64(), upper.Int64()
		result.MinQuantityMilli = &minimum
		result.MaxQuantityMilli = &maximum
		if minimum > 0 {
			recipe := new(big.Int).Sub(lower, &expiredAdditions)
			if countedAt != nil {
				mixedExpiry, err := countMayIncludeExpiredLots(ctx, tx, account, key, count, day)
				if err != nil {
					return err
				}
				if mixedExpiry {
					// The count cannot identify how much of its baseline is unexpired.
					recipe = &eligibleAfterCount
				}
			}
			if recipe.Cmp(lower) > 0 {
				recipe = lower
			}
			if recipe.Sign() > 0 {
				result.RecipeAvailableMilli = new(recipe.Int64())
			}
		}
		switch {
		case maximum == 0:
			result.Status = "empty"
		case countedAt != nil && !adjusted:
			result.Status = "confirmed"
		default:
			result.Status = "calculated"
		}
		return nil
	})
	if err != nil {
		return CurrentInventory{}, err
	}
	return result, nil
}

func countSupersededByGroup(ctx context.Context, tx pgx.Tx, account string, exact StockCount, counts []stockCountEvidence) (bool, error) {
	var newer []stockCountEvidence
	for _, row := range counts {
		if row.count.QuantityUnit == exact.QuantityUnit && row.count.CountedAt.After(exact.CountedAt) {
			newer = append(newer, row)
		}
	}
	if len(newer) == 0 {
		return false, nil
	}
	if latestBroaderCount(newer, stockProductEvidence{lotName: exact.Name}, exact.QuantityUnit, time.Time{}, time.Time{}) != nil {
		return true, nil
	}
	// The count may refer to a short receipt label while the group refers
	// to the linked product's name. Check both using the same snapshot.
	rows, err := tx.Query(ctx, `SELECT `+stockLotEvidenceColumns+`
		`+stockLotEvidenceSources+`
		WHERE l.account_id=$1 AND l.quantity_unit=$2`, account, exact.QuantityUnit)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	key := stockCountNameKey(exact.Name)
	for rows.Next() {
		var evidence stockProductEvidence
		p := &evidence.product
		if err := rows.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity); err != nil {
			return false, err
		}
		if stockCountNameKey(evidence.lotName) == key &&
			latestBroaderCount(newer, evidence, exact.QuantityUnit, time.Time{}, time.Time{}) != nil {
			return true, nil
		}
	}
	return false, rows.Err()
}

// A group count can exclude an old lot without allocating the total to a
// variant. A lot is provably newer only when bought and registered later.
func latestBroaderCount(counts []stockCountEvidence, evidence stockProductEvidence, unit string, purchasedAt, receivedAt time.Time) *StockCount {
	var latest *StockCount
	lotKey := stockCountNameKey(evidence.lotName)
	for i := range counts {
		row := &counts[i]
		count := &row.count
		if count.QuantityUnit != unit || row.key == lotKey ||
			purchasedAt.After(count.CountedAt) && receivedAt.After(count.CountedAt) ||
			len(row.query.terms) == 0 {
			continue
		}
		query := row.query
		query.terms = normalizeStockWords(slices.Clone(query.terms))
		if !evidence.matches(row.query) && !compactStockMatches(query, evidence) {
			continue
		}
		if latest == nil || count.CountedAt.After(latest.CountedAt) ||
			count.CountedAt.Equal(latest.CountedAt) && count.QuantityMilli > latest.QuantityMilli {
			latest = count
		}
	}
	return latest
}

func countMayIncludeExpiredLots(ctx context.Context, tx pgx.Tx, account, key string, count StockCount, day string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT `+stockLotEvidenceColumns+`,
		l.quantity_unit, `+stockLotPurchaseTime+`, l.received_at
	`+stockLotEvidenceSources+`
	WHERE l.account_id = $1 AND l.expires_on < $2::text::date AND l.remaining_quantity_milli > 0
		AND (`+stockLotPurchaseTime+` <= $3 OR l.received_at <= $3)`, account, day, count.CountedAt)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	query, _ := parseStockCountName(count.Name)
	counts := []stockCountEvidence{{count: count, key: key, query: query}}
	for rows.Next() {
		var evidence stockProductEvidence
		var unit string
		var purchasedAt, receivedAt time.Time
		p := &evidence.product
		if err := rows.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity,
			&unit, &purchasedAt, &receivedAt); err != nil {
			return false, err
		}
		if exact, possible := stockAvailabilityCountCoverage(counts, evidence, unit, purchasedAt, receivedAt); exact || possible {
			return true, nil
		}
	}
	return false, rows.Err()
}
