package nutrition

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type ExternalNutrientSource interface {
	Name() string
	SupportedNutrients() []string
	Lookup(context.Context, ProductIdentity) (ExternalNutrientResult, error)
}

// TemporaryNutrientSourceError allows the worker to schedule another attempt.
type TemporaryNutrientSourceError struct {
	Err        error
	RetryAfter time.Duration
}

func (err *TemporaryNutrientSourceError) Error() string {
	if cause := err.Unwrap(); cause != nil {
		return cause.Error()
	}
	return "temporary nutrient source failure"
}

func (err *TemporaryNutrientSourceError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

type ExternalNutrientCandidate struct {
	NutrientCode string `json:"nutrient_code"`
	AmountMilli  int64  `json:"amount_milli"`
	Unit         string `json:"unit"`
	BasisMilli   int64  `json:"basis_milli"`
	BasisUnit    string `json:"basis_unit"`
}

type ExternalNutrientResult struct {
	Source    string                      `json:"source"`
	Status    string                      `json:"status"`
	SourceURL string                      `json:"source_url,omitempty"`
	Nutrients []ExternalNutrientCandidate `json:"nutrients,omitempty"`
}

const externalNutrientLeaseSeconds = 30

type externalNutrientClaim struct {
	job      nutrientSearchJob
	local    localNutrientEvidence
	identity ProductIdentity
	token    string
}

func externalNutrientIdentity(identity *ProductIdentity) bool {
	if identity == nil || identity.Variant == nil || identity.Variant.PackageUnit != "g" ||
		identity.Variant.PackageQuantityMilli <= 0 || !validProductName(identity.Variant.Brand) ||
		!validProductName(identity.Variant.Name) {
		return false
	}
	_, valid := CanonicalProductGTIN(identity.GTIN)
	return valid
}

func missingNutrientCodes(supported, covered []string, external *ExternalNutrientResult) []string {
	known := make(map[string]bool, len(covered))
	for _, code := range covered {
		known[code] = true
	}
	if external != nil {
		for _, nutrient := range external.Nutrients {
			known[nutrient.NutrientCode] = true
		}
	}
	var missing []string
	for _, code := range supported {
		if !known[code] {
			missing = append(missing, code)
			known[code] = true
		}
	}
	slices.Sort(missing)
	return missing
}

func automaticRetryDelay(err error, retries int) time.Duration {
	var temporary *TemporaryNutrientSourceError
	if !errors.As(err, &temporary) || temporary == nil {
		return 0
	}
	switch retries {
	case 0:
		return max(time.Minute, temporary.RetryAfter)
	case 1:
		return max(5*time.Minute, temporary.RetryAfter)
	default:
		return 0
	}
}

func projectExternalNutrients(sourceName string, supported, covered []string, supplied ExternalNutrientResult, lookupErr error) ExternalNutrientResult {
	result := ExternalNutrientResult{Source: sourceName, Status: "unavailable"}
	if lookupErr != nil {
		return result
	}
	switch supplied.Status {
	case "found", "not_found", "identity_mismatch", "no_supported_values":
		result.Status = supplied.Status
	default:
		return result
	}
	if validProductNutrientSource(supplied.SourceURL) {
		result.SourceURL = supplied.SourceURL
	}
	if supplied.Status != "found" {
		return result
	}
	if result.SourceURL == "" {
		result.Status = "unavailable"
		return result
	}

	hasSupportedValue := false
	seen := make(map[string]bool, len(supported))
	for _, candidate := range supplied.Nutrients {
		if !slices.Contains(supported, candidate.NutrientCode) || candidate.BasisUnit != "g" || candidate.BasisMilli != 100_000 ||
			!validProductNutrientValue(ProductNutrientInput{
				NutrientCode: candidate.NutrientCode, AmountMilli: &candidate.AmountMilli, Unit: candidate.Unit,
				BasisMilli: candidate.BasisMilli, BasisUnit: candidate.BasisUnit,
			}) {
			continue
		}
		hasSupportedValue = true
		if !slices.Contains(covered, candidate.NutrientCode) && !seen[candidate.NutrientCode] {
			result.Nutrients = append(result.Nutrients, candidate)
			seen[candidate.NutrientCode] = true
		}
	}
	switch {
	case !hasSupportedValue:
		result.Status = "no_supported_values"
	case len(result.Nutrients) == 0:
		result.Status = "no_additional_values"
	}
	return result
}

func (s *Store) ProcessNextExternalNutrientSearch(ctx context.Context, source ExternalNutrientSource) (bool, error) {
	if source == nil {
		return s.ProcessNextNutrientSearch(ctx)
	}
	supported := source.SupportedNutrients()
	var claim externalNutrientClaim
	processed := false
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		job, err := nextNutrientSearch(ctx, tx, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		local, err := readLocalNutrientEvidence(ctx, tx, job)
		if err != nil {
			return err
		}
		processed = true
		outcome := nutrientSearchOutcome{missingCodes: missingNutrientCodes(supported, local.coveredCodes, nil)}
		if len(outcome.missingCodes) == 0 {
			return finishNutrientSearch(ctx, tx, job, local, outcome)
		}

		// Read without a product lock. Evidence writers lock the product before
		// updating a job, so a worker holding the job must not reverse that order.
		var identity *ProductIdentity
		if err := tx.QueryRow(ctx, `SELECT identity FROM food_products WHERE account_id=$1 AND id=$2`,
			job.account, job.productID).Scan(&identity); err != nil {
			return err
		}
		if !externalNutrientIdentity(identity) {
			return finishNutrientSearch(ctx, tx, job, local, outcome)
		}
		claim = externalNutrientClaim{job: job, local: local, identity: *identity}
		return tx.QueryRow(ctx, `UPDATE product_nutrient_searches
			SET claim_token=gen_random_uuid(), claim_until=statement_timestamp()+($4::integer * interval '1 second')
			WHERE account_id=$1 AND product_id=$2 AND id=$3 RETURNING claim_token::text`,
			job.account, job.productID, job.id, externalNutrientLeaseSeconds).Scan(&claim.token)
	})
	if err != nil {
		return false, err
	}
	if claim.token == "" {
		return processed, nil
	}

	// The claim is committed before any network call. An abandoned claim expires,
	// while a changed source or a new claim fences the old response.
	supplied, lookupErr := source.Lookup(ctx, claim.identity)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	result := projectExternalNutrients(source.Name(), supported, claim.local.coveredCodes, supplied, lookupErr)
	err = finishNutrientSearch(ctx, s.db, claim.job, claim.local, nutrientSearchOutcome{
		external:     &result,
		claimToken:   &claim.token,
		missingCodes: missingNutrientCodes(supported, claim.local.coveredCodes, &result),
		retryDelay:   automaticRetryDelay(lookupErr, claim.job.automaticRetryCount),
	})
	return err == nil, err
}
