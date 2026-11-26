package nutrition

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

type ExternalNutrientSource interface {
	Name() string
	SupportedNutrients() []string
	Lookup(context.Context, ProductIdentity) (ExternalNutrientResult, error)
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

func needsExternalNutrients(supported, covered []string) bool {
	for _, code := range supported {
		if !slices.Contains(covered, code) {
			return true
		}
	}
	return false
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
		job, err := nextNutrientSearch(ctx, tx)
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
		if !needsExternalNutrients(supported, local.coveredCodes) {
			return finishNutrientSearch(ctx, tx, job, local, nil, nil)
		}

		// Read without a product lock. Evidence writers lock the product before
		// updating a job, so a worker holding the job must not reverse that order.
		var identity *ProductIdentity
		if err := tx.QueryRow(ctx, `SELECT identity FROM food_products WHERE account_id=$1 AND id=$2`,
			job.account, job.productID).Scan(&identity); err != nil {
			return err
		}
		if !externalNutrientIdentity(identity) {
			return finishNutrientSearch(ctx, tx, job, local, nil, nil)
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
	err = finishNutrientSearch(ctx, s.db, claim.job, claim.local, &result, &claim.token)
	return err == nil, err
}
