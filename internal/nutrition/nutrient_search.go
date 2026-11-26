package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrNutrientSearchNotFound      = errors.New("nutrient search not found")
	ErrNutrientSearchNeedsIdentity = errors.New("nutrient search requires an identified product")
)

type NutrientSearch struct {
	ID                   string    `json:"id"`
	ProductID            string    `json:"product_id"`
	Status               string    `json:"status"`
	Priority             bool      `json:"priority"`
	QueuedAt             time.Time `json:"queued_at"`
	UpdatedAt            time.Time `json:"updated_at"`
	CompositionVersionID *string   `json:"composition_version_id,omitempty"`
	PackageReadingID     *string   `json:"package_reading_id,omitempty"`
}

const nutrientSearchColumns = `id::text, product_id::text, status, priority, queued_at, updated_at,
	composition_version_id::text, package_reading_id::text`

const nutrientSearchQuery = `SELECT ` + nutrientSearchColumns + ` FROM product_nutrient_searches
	WHERE account_id=$1 AND product_id=$2`

func readNutrientSearch(row pgx.Row) (NutrientSearch, error) {
	var search NutrientSearch
	err := row.Scan(&search.ID, &search.ProductID, &search.Status, &search.Priority, &search.QueuedAt, &search.UpdatedAt,
		&search.CompositionVersionID, &search.PackageReadingID)
	if errors.Is(err, pgx.ErrNoRows) {
		return NutrientSearch{}, ErrNutrientSearchNotFound
	}
	if err != nil {
		return NutrientSearch{}, err
	}
	search.QueuedAt = search.QueuedAt.UTC()
	search.UpdatedAt = search.UpdatedAt.UTC()
	return search, nil
}

func (s *Store) NutrientSearch(ctx context.Context, account, productID string) (NutrientSearch, error) {
	productID, valid := canonicalUUID(productID)
	if !valid {
		return NutrientSearch{}, ErrNutrientSearchNotFound
	}
	return readNutrientSearch(s.db.QueryRow(ctx, nutrientSearchQuery, account, productID))
}

// Source writers and job creation serialize on the product even if the job does
// not exist yet. NO KEY UPDATE remains compatible with foreign-key checks.
func lockNutrientSearchProduct(ctx context.Context, tx pgx.Tx, account, productID string) (Product, error) {
	return readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
		WHERE account_id=$1 AND id=$2 FOR NO KEY UPDATE`, account, productID))
}

func (s *Store) PrioritizeNutrientSearch(ctx context.Context, account, productID string) (NutrientSearch, error) {
	productID, valid := canonicalUUID(productID)
	if !valid {
		return NutrientSearch{}, ErrProductNotFound
	}
	var search NutrientSearch
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		product, err := lockNutrientSearchProduct(ctx, tx, account, productID)
		if err != nil {
			return err
		}
		if product.Identity == nil || (product.Identity.GTIN == "" && product.Identity.Variant == nil) {
			return ErrNutrientSearchNeedsIdentity
		}
		search, err = readNutrientSearch(tx.QueryRow(ctx, `INSERT INTO product_nutrient_searches AS job (account_id, product_id, priority)
			VALUES ($1,$2,true)
			ON CONFLICT (account_id, product_id) DO UPDATE SET
				status='queued', priority=true,
				queued_at=CASE WHEN job.status='queued' THEN job.queued_at ELSE statement_timestamp() END,
				updated_at=GREATEST(job.updated_at, statement_timestamp())
			WHERE job.status='no_local_evidence' OR (job.status='queued' AND NOT job.priority)
			RETURNING `+nutrientSearchColumns, account, productID))
		if errors.Is(err, ErrNutrientSearchNotFound) {
			search, err = readNutrientSearch(tx.QueryRow(ctx, nutrientSearchQuery, account, productID))
		}
		return err
	})
	if err != nil {
		return NutrientSearch{}, err
	}
	return search, nil
}

func enqueueReceiptNutrientSearches(ctx context.Context, tx pgx.Tx, account, receiptID string, position *int) error {
	_, err := tx.Exec(ctx, `WITH confirmed AS (
		SELECT DISTINCT i.account_id, i.product_id
		FROM food_receipt_items i JOIN food_receipts r ON (r.account_id, r.id) = (i.account_id, i.receipt_id)
		WHERE i.account_id=$1 AND i.receipt_id=$2 AND i.product_id IS NOT NULL
		  AND ($3::integer IS NULL OR i.position=$3) AND r.purchased_at <= transaction_timestamp()
	), locked AS (
		SELECT p.account_id, p.id AS product_id
		FROM confirmed c JOIN food_products p ON (p.account_id,p.id) = (c.account_id,c.product_id)
		ORDER BY p.account_id, p.id
		FOR NO KEY UPDATE OF p
	)
	INSERT INTO product_nutrient_searches (account_id, product_id)
	SELECT account_id, product_id FROM locked ORDER BY account_id, product_id
	ON CONFLICT (account_id, product_id) DO NOTHING`, account, receiptID, position)
	return err
}

// Creating evidence for an existing job dirties its projection. A queued job
// already includes the latest committed evidence when it acquires the row.
func requeueNutrientSearch(ctx context.Context, tx pgx.Tx, account, productID string) error {
	if _, err := lockNutrientSearchProduct(ctx, tx, account, productID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE product_nutrient_searches SET
		priority=CASE WHEN status='queued' THEN priority ELSE false END,
		queued_at=CASE WHEN status='queued' THEN queued_at ELSE statement_timestamp() END,
		updated_at=CASE WHEN status='queued' THEN updated_at ELSE GREATEST(updated_at, statement_timestamp()) END,
		status='queued', composition_version_id=NULL, package_reading_id=NULL
		WHERE account_id=$1 AND product_id=$2`, account, productID)
	return err
}

const localNutrientEvidenceQuery = `WITH latest_composition AS (
	SELECT id FROM food_product_composition_versions
	WHERE account_id=$1 AND product_id=$2 ORDER BY recorded_at DESC,id DESC LIMIT 1
), latest_reading AS (
	SELECT id, claims FROM product_package_readings
	WHERE account_id=$1 AND product_id=$2 ORDER BY recorded_at DESC,id DESC LIMIT 1
)
SELECT
	(SELECT v.id::text FROM latest_composition v WHERE EXISTS (
		SELECT 1 FROM food_product_nutrients n
		WHERE n.account_id=$1 AND n.product_id=$2 AND n.composition_version_id=v.id
		  AND (n.amount_milli IS NOT NULL OR (n.min_milli IS NOT NULL AND n.max_milli IS NOT NULL))
	)),
	(SELECT r.id::text FROM latest_reading r WHERE r.claims @> '[{"status":"extracted"}]'::jsonb)`

func (s *Store) ProcessNextNutrientSearch(ctx context.Context) (bool, error) {
	processed := false
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var id, account, productID string
		err := tx.QueryRow(ctx, `SELECT id::text, account_id, product_id::text FROM product_nutrient_searches
			WHERE status='queued' ORDER BY priority DESC, queued_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`).
			Scan(&id, &account, &productID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		var compositionVersionID, packageReadingID *string
		if err := tx.QueryRow(ctx, localNutrientEvidenceQuery, account, productID).Scan(&compositionVersionID, &packageReadingID); err != nil {
			return err
		}
		status := "no_local_evidence"
		if compositionVersionID != nil || packageReadingID != nil {
			status = "found"
		}
		_, err = tx.Exec(ctx, `UPDATE product_nutrient_searches SET
			status=$4, priority=false, composition_version_id=$5, package_reading_id=$6,
			updated_at=statement_timestamp() WHERE account_id=$1 AND product_id=$2 AND id=$3`,
			account, productID, id, status, compositionVersionID, packageReadingID)
		processed = err == nil
		return err
	})
	return processed && err == nil, err
}
