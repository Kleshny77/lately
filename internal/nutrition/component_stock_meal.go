package nutrition

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type CreateComponentStockMeal struct {
	Meal       CreateMeal            `json:"meal"`
	Components []ComponentStockInput `json:"components"`
}

type ComponentStockInput struct {
	Name                   string      `json:"name"`
	Debit                  *StockDebit `json:"debit,omitempty"`
	ExpectedRemainingMilli *int64      `json:"expected_remaining_milli,omitempty"`
}

type ComponentStockStatus string
type ComponentStockReason string

const (
	ComponentStockCompleted ComponentStockStatus = "completed"
	ComponentStockPending   ComponentStockStatus = "pending"

	ComponentQuantityUnknown ComponentStockReason = "quantity_unknown"
	ComponentStockNeedsCheck ComponentStockReason = "stock_needs_check"

	createComponentStockMealOperation = "create_component_stock_meal"
)

type ComponentStockResult struct {
	Name           string               `json:"name"`
	Status         ComponentStockStatus `json:"status"`
	Reason         ComponentStockReason `json:"reason,omitempty"`
	Debit          *StockDebit          `json:"debit,omitempty"`
	RequestedDebit *StockDebit          `json:"requested_debit,omitempty"`
}

type ComponentStockMeal struct {
	Meal       Meal                   `json:"meal"`
	Components []ComponentStockResult `json:"components"`
}

func normalizeComponentStockMeal(input CreateComponentStockMeal) (CreateComponentStockMeal, pgtype.UUID, error) {
	if input.Meal.StockDebit != nil || input.Meal.StockDebitPendingReason != nil ||
		input.Meal.ProductID != nil || input.Meal.CompositionVersionID != nil || input.Meal.ProteinEstimate != nil {
		return input, pgtype.UUID{}, InvalidStockInput{Field: "meal"}
	}
	meal, version, err := normalizeMealCreation(input.Meal)
	if err != nil {
		return input, version, err
	}
	input.Meal = meal
	if len(input.Components) < 1 || len(input.Components) > 100 {
		return input, version, InvalidStockInput{Field: "components"}
	}
	input.Components = append([]ComponentStockInput(nil), input.Components...)
	expected := make(map[string]int64)
	for index := range input.Components {
		item := &input.Components[index]
		field := fmt.Sprintf("components[%d].", index)
		name, _, err := stockCountName(item.Name)
		if err != nil {
			return input, version, InvalidStockInput{Field: field + "name"}
		}
		item.Name = name
		if item.Debit == nil {
			if item.ExpectedRemainingMilli != nil {
				return input, version, InvalidStockInput{Field: field + "expected_remaining_milli"}
			}
			continue
		}
		if item.ExpectedRemainingMilli == nil || *item.ExpectedRemainingMilli < 0 {
			return input, version, InvalidStockInput{Field: field + "expected_remaining_milli"}
		}
		debit := *item.Debit
		id, ok := canonicalUUID(debit.LotID)
		if !ok {
			return input, version, InvalidStockInput{Field: field + "debit.lot_id"}
		}
		debit.LotID = id
		if err := debit.validate(field + "debit."); err != nil {
			return input, version, err
		}
		if previous, ok := expected[id]; ok && previous != *item.ExpectedRemainingMilli {
			return input, version, InvalidStockInput{Field: field + "expected_remaining_milli"}
		}
		expected[id] = *item.ExpectedRemainingMilli
		item.Debit = &debit
	}
	return input, version, nil
}

func (s *Store) CreateComponentStockMeal(ctx context.Context, account, operation string, input CreateComponentStockMeal) (ComponentStockMeal, error) {
	input, version, err := normalizeComponentStockMeal(input)
	if err != nil {
		return ComponentStockMeal{}, err
	}
	return applyMealOperation(ctx, s, account, operation, createComponentStockMealOperation, input, syncUpsert,
		input.Meal.VoiceTranscript, func(tx pgx.Tx) (ComponentStockMeal, error) {
			meal, err := insertRecordedWeightMeal(ctx, tx, account, input.Meal, version)
			if err != nil {
				return ComponentStockMeal{}, err
			}
			items, err := s.recordMealComponents(ctx, tx, account, meal, input.Components)
			return ComponentStockMeal{Meal: meal, Components: items}, err
		}, func(result ComponentStockMeal) Meal { return result.Meal })
}

func (s *Store) ComponentStockMealRecording(ctx context.Context, account, operation string, input CreateComponentStockMeal) (*ComponentStockMeal, error) {
	input, _, err := normalizeComponentStockMeal(input)
	if err != nil {
		return nil, err
	}
	fingerprint, err := mealOperationFingerprint(createComponentStockMealOperation, input)
	if err != nil {
		return nil, err
	}
	result, err := readMealOperation[ComponentStockMeal](ctx, s.db, account, operation, fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

type componentLotPlan struct {
	usable bool
	first  time.Time
	last   time.Time
}

func (s *Store) recordMealComponents(ctx context.Context, tx pgx.Tx, account string, meal Meal, inputs []ComponentStockInput) ([]ComponentStockResult, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return nil, err
	}
	var counts []stockCountEvidence
	for _, item := range inputs {
		if item.Debit != nil {
			var err error
			counts, err = currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
			if err != nil {
				return nil, err
			}
			break
		}
	}
	plans := make(map[string]componentLotPlan)
	responses := make([]ComponentStockResult, 0, len(inputs))
	for index, item := range inputs {
		result := ComponentStockResult{Name: item.Name, Status: ComponentStockPending, Reason: ComponentQuantityUnknown}
		var plan componentLotPlan
		if item.Debit != nil {
			result.Reason, result.RequestedDebit = ComponentStockNeedsCheck, item.Debit
			var exists bool
			if plan, exists = plans[item.Debit.LotID]; !exists {
				var err error
				plan, err = s.planComponentLot(ctx, tx, account, *item.Debit, *item.ExpectedRemainingMilli, meal.ConsumedAt, now, counts)
				if err != nil {
					return nil, err
				}
				plans[item.Debit.LotID] = plan
			}
			if plan.usable {
				_, err := debitStockLotForFood(ctx, tx, account, *item.Debit)
				switch {
				case err == nil:
					result.Status, result.Reason, result.Debit, result.RequestedDebit = ComponentStockCompleted, "", item.Debit, nil
				case errors.Is(err, ErrInsufficientStock), errors.Is(err, ErrStockUnitMismatch),
					errors.Is(err, ErrStockProductMismatch), errors.Is(err, ErrStockLotNotFound):
					// Keep the confirmed meal and the other eligible components.
				default:
					return nil, err
				}
			}
		}
		if err := insertMealComponent(ctx, tx, account, meal.ID, index+1, item, result, plan); err != nil {
			return nil, err
		}
		responses = append(responses, result)
	}
	return responses, nil
}

func (s *Store) planComponentLot(ctx context.Context, tx pgx.Tx, account string, debit StockDebit, expected int64,
	consumedAt *time.Time, now time.Time, counts []stockCountEvidence) (componentLotPlan, error) {
	var evidence stockProductEvidence
	var unit string
	var actual int64
	var expiry *string
	var purchased, received time.Time
	p := &evidence.product
	err := tx.QueryRow(ctx, `SELECT `+stockLotEvidenceColumns+`,
		l.quantity_unit, l.remaining_quantity_milli, l.expires_on::text, `+stockLotPurchaseTime+`, l.received_at
		`+stockLotEvidenceSources+`
		WHERE l.account_id=$1 AND l.id=$2 FOR UPDATE OF l`, account, debit.LotID).
		Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity, &unit, &actual, &expiry, &purchased, &received)
	if errors.Is(err, pgx.ErrNoRows) {
		return componentLotPlan{}, nil
	}
	if err != nil {
		return componentLotPlan{}, err
	}
	at := now
	if consumedAt != nil {
		at = *consumedAt
	}
	if actual != expected || unit != debit.QuantityUnit || purchased.After(at) || received.After(now) ||
		at.After(now) || stockExpiryStatus(expiry, s.inventoryDay(at)) == "expired" {
		return componentLotPlan{}, nil
	}
	if exact, possible := stockAvailabilityCountCoverage(counts, evidence, unit, purchased, received); exact || possible || stockIdentityConflict(evidence) {
		return componentLotPlan{}, nil
	}
	first := purchased
	if consumedAt != nil {
		first = at
	}
	return componentLotPlan{usable: true, first: first, last: at}, nil
}

func insertMealComponent(ctx context.Context, tx pgx.Tx, account, mealID string, position int, input ComponentStockInput,
	result ComponentStockResult, plan componentLotPlan) error {
	var lot *string
	var quantity *int64
	var first, last *time.Time
	if result.Debit != nil {
		lot, quantity, first, last = &result.Debit.LotID, &result.Debit.QuantityMilli, &plan.first, &plan.last
	}
	_, err := tx.Exec(ctx, `INSERT INTO meal_component_stock
		(account_id, meal_id, position, name, requested_debit, expected_remaining_milli, pending_reason,
		 lot_id, quantity_milli, spent_not_before, spent_not_after)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8,$9,$10,$11)`,
		account, mealID, position, input.Name, input.Debit, input.ExpectedRemainingMilli, string(result.Reason), lot, quantity, first, last)
	return err
}

func restoreComponentStockDebits(ctx context.Context, tx pgx.Tx, account, mealID string) error {
	type restoration struct {
		Lot      string
		Quantity int64
	}
	rows, err := tx.Query(ctx, `UPDATE meal_component_stock SET restored_at=statement_timestamp()
		WHERE account_id=$1 AND meal_id=$2 AND lot_id IS NOT NULL AND restored_at IS NULL
		RETURNING lot_id::text, quantity_milli`, account, mealID)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (restoration, error) {
		var item restoration
		err := row.Scan(&item.Lot, &item.Quantity)
		return item, err
	})
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := restoreLotQuantity(ctx, tx, account, item.Lot, item.Quantity); err != nil {
			return err
		}
	}
	return nil
}
