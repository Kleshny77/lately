package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var ErrPreparedBatchNotFound = errors.New("prepared batch not found")

type CreatePreparedBatch struct {
	Name        string       `json:"name"`
	YieldGrams  *int         `json:"yield_grams,omitempty"`
	Ingredients []StockDebit `json:"ingredients"`
}

type PreparedBatchFraction struct {
	Numerator   int64 `json:"numerator"`
	Denominator int64 `json:"denominator"`
}

type PreparedBatch struct {
	ID                string                `json:"id"`
	Name              string                `json:"name"`
	PreparedAt        time.Time             `json:"prepared_at"`
	YieldGrams        *int                  `json:"yield_grams,omitempty"`
	RemainingFraction PreparedBatchFraction `json:"remaining_fraction"`
	Ingredients       []StockDebit          `json:"ingredients"`
}

const (
	maxPreparedBatchIngredients = 100
	maxPreparedBatchYieldGrams  = 100_000
)

func normalizePreparedBatch(input CreatePreparedBatch) (CreatePreparedBatch, error) {
	input.Name = strings.TrimSpace(input.Name)
	if !validProductName(input.Name) {
		return CreatePreparedBatch{}, InvalidStockInput{Field: "name"}
	}
	ingredients, err := normalizePreparedBatchIngredients(input.YieldGrams, input.Ingredients)
	if err != nil {
		return CreatePreparedBatch{}, err
	}
	input.Ingredients = ingredients
	return input, nil
}

func normalizePreparedBatchIngredients(yieldGrams *int, ingredients []StockDebit) ([]StockDebit, error) {
	switch {
	case yieldGrams != nil && (*yieldGrams < 1 || *yieldGrams > maxPreparedBatchYieldGrams):
		return nil, InvalidStockInput{Field: "yield_grams"}
	case len(ingredients) < 1 || len(ingredients) > maxPreparedBatchIngredients:
		return nil, InvalidStockInput{Field: "ingredients"}
	}
	ingredients = slices.Clone(ingredients)
	seen := make(map[string]struct{}, len(ingredients))
	for index, ingredient := range ingredients {
		id, valid := canonicalUUID(ingredient.LotID)
		if !valid || ingredient.validate("") != nil {
			return nil, InvalidStockInput{Field: "ingredients"}
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, InvalidStockInput{Field: "ingredients"}
		}
		seen[id] = struct{}{}
		ingredients[index].LotID = id
	}
	return ingredients, nil
}

func canonicalUUID(raw string) (string, bool) {
	id := strings.ToLower(raw)
	var parsed pgtype.UUID
	return id, len(id) == 36 && parsed.Scan(id) == nil && parsed.String() == id
}

const preparedBatchColumns = `id::text, name, prepared_at, yield_grams, remaining_numerator, remaining_denominator`

func readPreparedBatch(row pgx.Row) (PreparedBatch, error) {
	var batch PreparedBatch
	err := row.Scan(&batch.ID, &batch.Name, &batch.PreparedAt, &batch.YieldGrams,
		&batch.RemainingFraction.Numerator, &batch.RemainingFraction.Denominator)
	if errors.Is(err, pgx.ErrNoRows) {
		return PreparedBatch{}, ErrPreparedBatchNotFound
	}
	if err != nil {
		return PreparedBatch{}, err
	}
	batch.PreparedAt = batch.PreparedAt.UTC()
	return batch, nil
}

func readPreparedBatchHeader(ctx context.Context, tx pgx.Tx, account, id string) (PreparedBatch, error) {
	return readPreparedBatch(tx.QueryRow(ctx, `SELECT `+preparedBatchColumns+` FROM prepared_batches
		WHERE account_id=$1 AND id=$2`, account, id))
}

func readPreparedBatchWithIngredients(ctx context.Context, tx pgx.Tx, account, id string) (PreparedBatch, error) {
	batch, err := readPreparedBatchHeader(ctx, tx, account, id)
	if err != nil {
		return PreparedBatch{}, err
	}
	rows, err := tx.Query(ctx, `SELECT lot_id::text, quantity_milli, quantity_unit FROM prepared_batch_ingredients
		WHERE account_id=$1 AND batch_id=$2 ORDER BY position`, account, id)
	if err != nil {
		return PreparedBatch{}, err
	}
	batch.Ingredients, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (StockDebit, error) {
		var ingredient StockDebit
		err := row.Scan(&ingredient.LotID, &ingredient.QuantityMilli, &ingredient.QuantityUnit)
		return ingredient, err
	})
	if err != nil {
		return PreparedBatch{}, err
	}
	return batch, nil
}

func (s *Store) PreparedBatch(ctx context.Context, account, id string) (PreparedBatch, error) {
	id, valid := canonicalUUID(id)
	if !valid {
		return PreparedBatch{}, ErrPreparedBatchNotFound
	}
	var batch PreparedBatch
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		batch, err = readPreparedBatchWithIngredients(ctx, tx, account, id)
		return err
	})
	if err != nil {
		return PreparedBatch{}, err
	}
	return batch, nil
}

func (s *Store) CreatePreparedBatch(ctx context.Context, account, operation string, input CreatePreparedBatch) (PreparedBatch, error) {
	input, err := normalizePreparedBatch(input)
	if err != nil {
		return PreparedBatch{}, err
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return PreparedBatch{}, err
	}
	return s.createPreparedBatchOperation(ctx, account, operation, sha256.Sum256(encoded), func(pgx.Tx) (CreatePreparedBatch, error) {
		return input, nil
	})
}

func (s *Store) createPreparedBatchOperation(ctx context.Context, account, operation string, fingerprint [32]byte,
	prepare func(pgx.Tx) (CreatePreparedBatch, error),
) (PreparedBatch, error) {
	var batch PreparedBatch
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var previousID string
		var previousFingerprint []byte
		err := tx.QueryRow(ctx, `SELECT id::text, fingerprint FROM prepared_batches WHERE account_id=$1 AND operation_id=$2`,
			account, operation).Scan(&previousID, &previousFingerprint)
		if err == nil {
			if !bytes.Equal(previousFingerprint, fingerprint[:]) {
				return ErrOperationReuse
			}
			batch, err = readPreparedBatchWithIngredients(ctx, tx, account, previousID)
			// The original POST returns the whole batch even if its remainder changes later.
			batch.RemainingFraction = PreparedBatchFraction{Numerator: 1, Denominator: 1}
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		input, err := prepare(tx)
		if err != nil {
			return err
		}
		batch, err = readPreparedBatch(tx.QueryRow(ctx, `INSERT INTO prepared_batches (account_id, operation_id, fingerprint, name, yield_grams)
			VALUES ($1,$2,$3,$4,$5) RETURNING `+preparedBatchColumns,
			account, operation, fingerprint[:], input.Name, input.YieldGrams))
		if err != nil {
			return err
		}

		for index, ingredient := range input.Ingredients {
			if _, err := debitStockLotForFood(ctx, tx, account, ingredient); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO prepared_batch_ingredients
				(account_id,batch_id,position,lot_id,quantity_milli,quantity_unit) VALUES ($1,$2,$3,$4,$5,$6)`,
				account, batch.ID, index+1, ingredient.LotID, ingredient.QuantityMilli, ingredient.QuantityUnit)
			if err != nil {
				return err
			}
		}
		batch.Ingredients = input.Ingredients
		return nil
	})
	if err != nil {
		return PreparedBatch{}, err
	}
	return batch, nil
}
