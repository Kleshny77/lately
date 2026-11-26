package nutrition

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const openFoodFactsSource = "open_food_facts"

type configuredNutrientSource struct {
	adapter   ExternalNutrientSource
	name      string
	supported []string
}

func (source configuredNutrientSource) needsLookup(attempts map[string]nutrientSourceAttempt, covered []string) bool {
	attempt, tried := attempts[source.name]
	return (!tried || attempt.due) && len(missingNutrientCodes(source.supported, covered)) > 0
}

func configuredNutrientSources(sources []ExternalNutrientSource) []configuredNutrientSource {
	var configured []configuredNutrientSource
	seen := make(map[string]bool, len(sources))
	for _, adapter := range sources {
		if adapter == nil {
			continue
		}
		name, supported := adapter.Name(), adapter.SupportedNutrients()
		if name == "" || seen[name] || len(supported) == 0 {
			continue
		}
		seen[name] = true
		configured = append(configured, configuredNutrientSource{adapter: adapter, name: name, supported: supported})
	}
	return configured
}

type nutrientSourceAttempt struct {
	result              ExternalNutrientResult
	automaticRetryCount int
	nextAttemptAt       *time.Time
	due                 bool
}

func readNutrientSourceAttempts(ctx context.Context, tx pgx.Tx, jobID string) (map[string]nutrientSourceAttempt, error) {
	rows, err := tx.Query(ctx, `SELECT source, result, automatic_retry_count, next_attempt_at,
		COALESCE(next_attempt_at <= statement_timestamp(), false)
		FROM product_nutrient_search_source_attempts WHERE search_id=$1`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attempts := make(map[string]nutrientSourceAttempt)
	for rows.Next() {
		var name string
		var attempt nutrientSourceAttempt
		if err := rows.Scan(&name, &attempt.result, &attempt.automaticRetryCount, &attempt.nextAttemptAt, &attempt.due); err != nil {
			return nil, err
		}
		attempts[name] = attempt
	}
	return attempts, rows.Err()
}

// Checkpoint each provider under the same parent lease, before starting the
// next lookup. Restarting a worker then keeps the successful prefix of a pass.
func (s *Store) recordNutrientSourceAttempt(ctx context.Context, claim externalNutrientClaim, result ExternalNutrientResult, delay time.Duration, consumeRetry bool) (nutrientSourceAttempt, bool, error) {
	var interval pgtype.Interval
	if delay > 0 {
		microseconds := delay.Microseconds()
		if delay%time.Microsecond != 0 {
			microseconds++
		}
		interval = pgtype.Interval{Microseconds: microseconds, Valid: true}
	}
	attempt := nutrientSourceAttempt{result: result}
	err := s.db.QueryRow(ctx, `WITH leased_search AS (
		SELECT id FROM product_nutrient_searches WHERE id=$1 AND claim_token=$2
			AND claim_until > statement_timestamp() FOR UPDATE
	)
	INSERT INTO product_nutrient_search_source_attempts AS old
		(search_id, source, result, automatic_retry_count, next_attempt_at)
	SELECT id, $3, $4::jsonb, CASE WHEN $5::interval IS NULL OR NOT $6 THEN 0 ELSE 1 END,
		statement_timestamp()+$5::interval FROM leased_search
	ON CONFLICT (search_id, source) DO UPDATE SET result=EXCLUDED.result,
		automatic_retry_count=old.automatic_retry_count+EXCLUDED.automatic_retry_count,
		next_attempt_at=EXCLUDED.next_attempt_at
	RETURNING automatic_retry_count, next_attempt_at`,
		claim.job.id, claim.token, result.Source, result, interval, consumeRetry).
		Scan(&attempt.automaticRetryCount, &attempt.nextAttemptAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nutrientSourceAttempt{}, false, nil
	}
	return attempt, err == nil, err
}

func projectNutrientSourceAttempts(local localNutrientEvidence, configured []configuredNutrientSource, attempts map[string]nutrientSourceAttempt) ([]ExternalNutrientResult, []string) {
	// Keep the preferred catalog first even when it's temporarily disabled.
	order := []string{openFoodFactsSource}
	var names []string
	for name := range attempts {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, source := range configured {
		if !slices.Contains(order, source.name) {
			order = append(order, source.name)
		}
	}
	for _, name := range names {
		if !slices.Contains(order, name) {
			order = append(order, name)
		}
	}
	covered := slices.Clone(local.coveredCodes)
	var results []ExternalNutrientResult
	for _, name := range order {
		attempt, exists := attempts[name]
		if !exists {
			continue
		}
		result := attempt.result
		if result.Status == "found" {
			result.Nutrients = nil
			for _, value := range attempt.result.Nutrients {
				if !slices.Contains(covered, value.NutrientCode) {
					covered = append(covered, value.NutrientCode)
					result.Nutrients = append(result.Nutrients, value)
				}
			}
			if len(result.Nutrients) == 0 {
				result.Status = "no_additional_values"
			}
		}
		results = append(results, result)
	}
	return results, covered
}

func nutrientSourceOutcome(local localNutrientEvidence, configured []configuredNutrientSource, attempts map[string]nutrientSourceAttempt) (nutrientSearchOutcome, []string) {
	results, covered := projectNutrientSourceAttempts(local, configured, attempts)
	var outcome nutrientSearchOutcome
	for _, result := range results {
		if result.Source == openFoodFactsSource {
			outcome.external = new(result)
			break
		}
	}
	if len(configured) > 1 || len(results) > 1 || (len(results) == 1 && outcome.external == nil) {
		outcome.externalResults = results
	}
	var supported, cancelled []string
	for _, source := range configured {
		supported = append(supported, source.supported...)
		attempt := attempts[source.name]
		if attempt.nextAttemptAt != nil && len(missingNutrientCodes(source.supported, covered)) == 0 {
			cancelled = append(cancelled, source.name)
		}
	}
	outcome.missingCodes = missingNutrientCodes(supported, covered)
	for name, attempt := range attempts {
		if !slices.Contains(cancelled, name) && attempt.nextAttemptAt != nil &&
			(outcome.nextAttemptAt == nil || attempt.nextAttemptAt.Before(*outcome.nextAttemptAt)) {
			outcome.nextAttemptAt = attempt.nextAttemptAt
		}
	}
	return outcome, cancelled
}

func finishNutrientSourcePass(ctx context.Context, tx pgx.Tx, job nutrientSearchJob, local localNutrientEvidence, outcome nutrientSearchOutcome, cancelled []string) (bool, error) {
	finished, err := finishNutrientSearch(ctx, tx, job, local, outcome)
	if !finished || err != nil || len(cancelled) == 0 {
		return finished, err
	}
	_, err = tx.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET next_attempt_at=NULL
		WHERE search_id=$1 AND source=ANY($2)`, job.id, cancelled)
	return err == nil, err
}
