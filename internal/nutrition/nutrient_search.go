package nutrition

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrNutrientSearchNotFound      = errors.New("nutrient search not found")
	ErrNutrientSearchNeedsIdentity = errors.New("nutrient search requires an identified product")
)

type NutrientSearch struct {
	ID                   string                   `json:"id"`
	ProductID            string                   `json:"product_id"`
	Status               string                   `json:"status"`
	Priority             bool                     `json:"priority"`
	QueuedAt             time.Time                `json:"queued_at"`
	UpdatedAt            time.Time                `json:"updated_at"`
	CompositionVersionID *string                  `json:"composition_version_id,omitempty"`
	PackageReadingID     *string                  `json:"package_reading_id,omitempty"`
	ExternalResult       *ExternalNutrientResult  `json:"external_result,omitempty"`
	ExternalResults      []ExternalNutrientResult `json:"external_results,omitempty"`
	NextAttemptAt        *time.Time               `json:"next_attempt_at,omitempty"`
	MissingNutrientCodes []string                 `json:"missing_nutrient_codes,omitempty"`
}

const nutrientSearchColumns = `id::text, product_id::text, status, priority, queued_at, updated_at,
	composition_version_id::text, package_reading_id::text, external_result, external_results, next_attempt_at, missing_nutrient_codes`

const nutrientSearchQuery = `SELECT ` + nutrientSearchColumns + ` FROM product_nutrient_searches
	WHERE account_id=$1 AND product_id=$2`

func readNutrientSearch(row pgx.Row) (NutrientSearch, error) {
	var search NutrientSearch
	err := row.Scan(&search.ID, &search.ProductID, &search.Status, &search.Priority, &search.QueuedAt, &search.UpdatedAt,
		&search.CompositionVersionID, &search.PackageReadingID, &search.ExternalResult, &search.ExternalResults, &search.NextAttemptAt, &search.MissingNutrientCodes)
	if errors.Is(err, pgx.ErrNoRows) {
		return NutrientSearch{}, ErrNutrientSearchNotFound
	}
	if err != nil {
		return NutrientSearch{}, err
	}
	search.QueuedAt = search.QueuedAt.UTC()
	search.UpdatedAt = search.UpdatedAt.UTC()
	if search.NextAttemptAt != nil {
		search.NextAttemptAt = new(search.NextAttemptAt.UTC())
	}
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
	return s.PrioritizeNutrientSearchWithSource(ctx, account, productID)
}

func (s *Store) PrioritizeNutrientSearchWithSource(ctx context.Context, account, productID string, sources ...ExternalNutrientSource) (NutrientSearch, error) {
	productID, valid := canonicalUUID(productID)
	if !valid {
		return NutrientSearch{}, ErrProductNotFound
	}
	configured := configuredNutrientSources(sources)
	var search NutrientSearch
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		product, err := lockNutrientSearchProduct(ctx, tx, account, productID)
		if err != nil {
			return err
		}
		if product.Identity == nil || (product.Identity.GTIN == "" && product.Identity.Variant == nil) {
			return ErrNutrientSearchNeedsIdentity
		}

		search, err = prioritizeNutrientSearch(ctx, tx, account, product, configured)
		return err
	})
	if err != nil {
		return NutrientSearch{}, err
	}
	return search, nil
}

func prioritizeNutrientSearch(ctx context.Context, tx pgx.Tx, account string, product Product, configured []configuredNutrientSource) (NutrientSearch, error) {
	current, err := readNutrientSearch(tx.QueryRow(ctx, nutrientSearchQuery+` FOR UPDATE`, account, product.ID))
	if errors.Is(err, ErrNutrientSearchNotFound) {
		return readNutrientSearch(tx.QueryRow(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id, priority)
			VALUES ($1,$2,true) RETURNING `+nutrientSearchColumns, account, product.ID))
	}
	if err != nil {
		return NutrientSearch{}, err
	}
	if current.NextAttemptAt != nil || current.Status == "queued" {
		if current.Priority {
			return current, nil
		}
		// Boost the existing attempt without changing its deadline or invalidating a worker's lease.
		return readNutrientSearch(tx.QueryRow(ctx, `UPDATE product_nutrient_searches
			SET priority=true, updated_at=GREATEST(updated_at, statement_timestamp())
			WHERE account_id=$1 AND product_id=$2 RETURNING `+nutrientSearchColumns, account, product.ID))
	}

	attempts, err := readNutrientSourceAttempts(ctx, tx, current.ID)
	if err != nil {
		return NutrientSearch{}, err
	}
	var resetSources []string
	expanding := false
	if len(configured) > 0 && externalNutrientIdentity(product.Identity) {
		local, err := readLocalNutrientEvidence(ctx, tx, nutrientSearchJob{account: account, productID: product.ID})
		if err != nil {
			return NutrientSearch{}, err
		}
		_, covered := projectNutrientSourceAttempts(local, configured, attempts)
		for _, source := range configured {
			if len(missingNutrientCodes(source.supported, covered)) == 0 {
				continue
			}
			attempt, tried := attempts[source.name]
			if !tried {
				expanding = true
			} else if attempt.result.Status == "unavailable" {
				resetSources = append(resetSources, source.name)
			}
		}
	}

	resetAll := current.Status == "no_local_evidence" && !expanding
	// The original local/manual endpoint may explicitly reset an unavailable OFF result.
	if len(configured) == 0 && current.ExternalResult != nil && current.ExternalResult.Status == "unavailable" {
		resetSources = append(resetSources, openFoodFactsSource)
	}
	if !resetAll && !expanding && len(resetSources) == 0 {
		return current, nil
	}
	if !expanding && (resetAll || len(resetSources) != 0) {
		if _, err := tx.Exec(ctx, `DELETE FROM product_nutrient_search_source_attempts
			WHERE search_id=$1 AND ($2::boolean OR source=ANY($3))`, current.ID, resetAll, resetSources); err != nil {
			return NutrientSearch{}, err
		}
	}
	return readNutrientSearch(tx.QueryRow(ctx, `UPDATE product_nutrient_searches
		SET status='queued', priority=true, external_result=NULL, external_results=NULL,
			composition_version_id=NULL, package_reading_id=NULL, next_attempt_at=NULL,
			queued_at=statement_timestamp(), updated_at=GREATEST(updated_at, statement_timestamp()), missing_nutrient_codes=NULL
		WHERE account_id=$1 AND product_id=$2 RETURNING `+nutrientSearchColumns, account, product.ID))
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
	_, err := tx.Exec(ctx, `WITH requeued AS (
		UPDATE product_nutrient_searches SET
		priority=CASE WHEN status='queued' THEN priority ELSE false END,
		queued_at=CASE WHEN status='queued' THEN queued_at ELSE statement_timestamp() END,
		updated_at=CASE WHEN status='queued' THEN updated_at ELSE GREATEST(updated_at, statement_timestamp()) END,
		status='queued', composition_version_id=NULL, package_reading_id=NULL, external_result=NULL, external_results=NULL,
		claim_token=NULL, claim_until=NULL, next_attempt_at=NULL, missing_nutrient_codes=NULL
		WHERE account_id=$1 AND product_id=$2 RETURNING id
	)
	DELETE FROM product_nutrient_search_source_attempts WHERE search_id IN (SELECT id FROM requeued)`, account, productID)
	return err
}

const localNutrientEvidenceQuery = `WITH latest_composition AS (
	SELECT id FROM food_product_composition_versions
	WHERE account_id=$1 AND product_id=$2 ORDER BY recorded_at DESC,id DESC LIMIT 1
), latest_reading AS (
	SELECT id, claims FROM product_package_readings
	WHERE account_id=$1 AND product_id=$2 ORDER BY recorded_at DESC,id DESC LIMIT 1
), composition_codes AS (
	SELECT n.nutrient_code FROM food_product_nutrients n JOIN latest_composition v ON v.id=n.composition_version_id
	WHERE n.account_id=$1 AND n.product_id=$2
	  AND (n.amount_milli IS NOT NULL OR (n.min_milli IS NOT NULL AND n.max_milli IS NOT NULL))
), package_codes AS (
	SELECT claim->>'nutrient_code' AS nutrient_code
	FROM latest_reading r CROSS JOIN LATERAL jsonb_array_elements(r.claims) AS extracted(claim)
	WHERE claim->>'status'='extracted' AND claim->>'nutrient_code' IS NOT NULL
)
SELECT
	(SELECT id::text FROM latest_composition WHERE EXISTS (SELECT 1 FROM composition_codes)),
	(SELECT id::text FROM latest_reading WHERE EXISTS (SELECT 1 FROM package_codes)),
	ARRAY(SELECT nutrient_code FROM composition_codes UNION SELECT nutrient_code FROM package_codes)`

type localNutrientEvidence struct {
	compositionVersionID, packageReadingID *string
	coveredCodes                           []string
}

type nutrientSearchJob struct {
	id, account, productID string
}

func nextNutrientSearch(ctx context.Context, tx pgx.Tx, configuredSources []string) (nutrientSearchJob, error) {
	var job nutrientSearchJob
	err := tx.QueryRow(ctx, `SELECT j.id::text, j.account_id, j.product_id::text FROM product_nutrient_searches j
		WHERE (j.status='queued' OR (cardinality($1::text[]) > 0 AND j.next_attempt_at <= statement_timestamp()
			AND (j.claim_token IS NOT NULL OR EXISTS (
				SELECT 1 FROM product_nutrient_search_source_attempts a WHERE a.search_id=j.id
					AND a.source=ANY($1) AND a.next_attempt_at <= statement_timestamp()
			))))
			AND (j.claim_until IS NULL OR j.claim_until <= statement_timestamp())
		ORDER BY j.priority DESC, j.queued_at, j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`, configuredSources).
		Scan(&job.id, &job.account, &job.productID)
	return job, err
}

func readLocalNutrientEvidence(ctx context.Context, tx pgx.Tx, job nutrientSearchJob) (localNutrientEvidence, error) {
	var evidence localNutrientEvidence
	err := tx.QueryRow(ctx, localNutrientEvidenceQuery, job.account, job.productID).
		Scan(&evidence.compositionVersionID, &evidence.packageReadingID, &evidence.coveredCodes)
	return evidence, err
}

type nutrientSearchOutcome struct {
	external        *ExternalNutrientResult
	externalResults []ExternalNutrientResult
	claimToken      *string
	missingCodes    []string
	nextAttemptAt   *time.Time
}

func finishNutrientSearch(ctx context.Context, tx pgx.Tx, job nutrientSearchJob, local localNutrientEvidence, outcome nutrientSearchOutcome) (bool, error) {
	status := "no_local_evidence"
	if local.compositionVersionID != nil || local.packageReadingID != nil ||
		(outcome.external != nil && len(outcome.external.Nutrients) > 0) ||
		slices.ContainsFunc(outcome.externalResults, func(result ExternalNutrientResult) bool { return len(result.Nutrients) > 0 }) {
		status = "found"
	}
	tag, err := tx.Exec(ctx, `UPDATE product_nutrient_searches SET
		status=$4, priority=priority AND $11::timestamptz IS NOT NULL, composition_version_id=$5, package_reading_id=$6,
		external_result=$7, external_results=$8, claim_token=NULL, claim_until=NULL,
		updated_at=GREATEST(updated_at, statement_timestamp()), missing_nutrient_codes=$10, next_attempt_at=$11
		WHERE account_id=$1 AND product_id=$2 AND id=$3 AND (status='queued' OR next_attempt_at IS NOT NULL)
		  AND ($9::uuid IS NULL OR (claim_token=$9 AND claim_until > statement_timestamp()))`,
		job.account, job.productID, job.id, status, local.compositionVersionID, local.packageReadingID,
		outcome.external, outcome.externalResults, outcome.claimToken, outcome.missingCodes, outcome.nextAttemptAt)
	return tag.RowsAffected() > 0, err
}

func (s *Store) ProcessNextNutrientSearch(ctx context.Context) (bool, error) {
	processed := false
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		job, err := nextNutrientSearch(ctx, tx, nil)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		if err := resolveReceiptPackageEvidence(ctx, tx, job); err != nil {
			return err
		}
		local, err := readLocalNutrientEvidence(ctx, tx, job)
		if err != nil {
			return err
		}
		attempts, err := readNutrientSourceAttempts(ctx, tx, job.id)
		if err != nil {
			return err
		}
		outcome, _ := nutrientSourceOutcome(local, nil, attempts)
		processed, err = finishNutrientSearch(ctx, tx, job, local, outcome)
		return err
	})
	return processed && err == nil, err
}
