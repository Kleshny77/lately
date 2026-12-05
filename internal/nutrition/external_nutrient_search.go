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
	// Deferred means no upstream request was made; waiting must not spend a retry.
	Deferred bool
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
	Source        string                      `json:"source"`
	Status        string                      `json:"status"`
	SourceURL     string                      `json:"source_url,omitempty"`
	Nutrients     []ExternalNutrientCandidate `json:"nutrients,omitempty"`
	OfficialLabel bool                        `json:"-"`
}

const externalNutrientLeaseSeconds = 30

type externalNutrientClaim struct {
	job            nutrientSearchJob
	local          localNutrientEvidence
	identity       *ProductIdentity
	token          string
	attempts       map[string]nutrientSourceAttempt
	confirmedCodes []string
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

func missingNutrientCodes(supported, covered []string) []string {
	known := make(map[string]bool, len(covered))
	for _, code := range covered {
		known[code] = true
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
	if temporary.Deferred {
		return max(0, temporary.RetryAfter)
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

func deferredNutrientSource(err error) bool {
	var temporary *TemporaryNutrientSourceError
	return errors.As(err, &temporary) && temporary != nil && temporary.Deferred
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
		if !slices.Contains(covered, candidate.NutrientCode) && (!seen[candidate.NutrientCode] || supplied.OfficialLabel) {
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

func (s *Store) ProcessNextExternalNutrientSearch(ctx context.Context, sources ...ExternalNutrientSource) (bool, error) {
	configured := configuredNutrientSources(sources)
	claim, err := s.claimNutrientSearch(ctx, configured)
	if err != nil || claim.token == "" {
		return false, err
	}
	if externalNutrientIdentity(claim.identity) {
		if err := s.checkpointNutrientSources(ctx, claim, configured); err != nil {
			if errors.Is(err, errNutrientClaimLost) {
				return true, nil
			}
			return false, err
		}
	}
	return s.finishNutrientClaim(ctx, claim, configured)
}

func (s *Store) claimNutrientSearch(ctx context.Context, configured []configuredNutrientSource) (externalNutrientClaim, error) {
	names := make([]string, 0, len(configured))
	for _, source := range configured {
		names = append(names, source.name)
	}

	var claim externalNutrientClaim
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		job, err := nextNutrientSearch(ctx, tx, names)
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

		// Evidence writers lock the product before updating the job. Read
		// without a product lock to avoid reversing that order.
		var identity *ProductIdentity
		if err := tx.QueryRow(ctx, `SELECT identity FROM food_products WHERE account_id=$1 AND id=$2`,
			job.account, job.productID).Scan(&identity); err != nil {
			return err
		}
		confirmedCodes := slices.Clone(local.compositionCodes)
		if externalNutrientIdentity(identity) && slices.ContainsFunc(configured, func(source configuredNutrientSource) bool {
			return source.official
		}) {
			reading, err := readNutrientSearchPackage(ctx, tx, job, local)
			if err != nil {
				return err
			}
			for _, nutrient := range confirmedNutrientEvidence(identity, reading, nil) {
				confirmedCodes = append(confirmedCodes, nutrient.NutrientCode)
			}
		}
		claim = externalNutrientClaim{job: job, local: local, identity: identity, attempts: attempts, confirmedCodes: confirmedCodes}
		return tx.QueryRow(ctx, `UPDATE product_nutrient_searches
			SET claim_token=gen_random_uuid(), claim_until=statement_timestamp()+($4::integer * interval '1 second')
			WHERE account_id=$1 AND product_id=$2 AND id=$3 RETURNING claim_token::text`,
			job.account, job.productID, job.id, externalNutrientLeaseSeconds).Scan(&claim.token)
	})
	return claim, err
}

func (s *Store) checkpointNutrientSources(ctx context.Context, claim externalNutrientClaim, configured []configuredNutrientSource) error {
	// Bound the whole external pass, leaving time to checkpoint and finish
	// before the shared lease expires. The claim commits before any lookup.
	lookupCtx, cancel := context.WithTimeout(ctx, (externalNutrientLeaseSeconds-5)*time.Second)
	defer cancel()
	for _, source := range configured {
		_, covered := projectNutrientSourceAttempts(claim.local, configured, claim.attempts)
		if !source.needsLookup(claim.attempts, covered, claim.confirmedCodes) {
			continue
		}
		previous := claim.attempts[source.name]
		supplied, lookupErr := source.adapter.Lookup(lookupCtx, *claim.identity)
		if err := lookupCtx.Err(); err != nil {
			return err
		}
		localCovered := claim.local.coveredCodes
		if source.official {
			// Compare verified sources before projecting away competing candidates.
			localCovered = claim.local.compositionCodes
		}
		supplied.OfficialLabel = source.official && supplied.OfficialLabel
		result := projectExternalNutrients(source.name, source.supported, localCovered, supplied, lookupErr)
		result.OfficialLabel = supplied.OfficialLabel && result.Status == "found"
		attempt, saved, err := s.recordNutrientSourceAttempt(ctx, claim, result, automaticRetryDelay(lookupErr, previous.automaticRetryCount), !deferredNutrientSource(lookupErr))
		if err != nil {
			return err
		}
		if !saved {
			return errNutrientClaimLost
		}
		claim.attempts[source.name] = attempt
	}
	return nil
}
