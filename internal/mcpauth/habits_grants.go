package mcpauth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func (s *GrantStore) HabitsAccess(ctx context.Context, ownerAccountID string, binding GrantBinding) (bool, error) {
	var enabled bool
	err := s.db.QueryRow(ctx, `
		SELECT owner_grant.can_read_habits
		FROM mcp_grants AS owner_grant
		JOIN account_identities AS identity ON identity.issuer = owner_grant.issuer
		  AND identity.subject = owner_grant.subject AND identity.account_id = owner_grant.account_id
		WHERE owner_grant.account_id = $1 AND owner_grant.issuer = $2 AND owner_grant.subject = $3
		  AND owner_grant.client_id = $4 AND owner_grant.resource = $5 AND owner_grant.revoked_at IS NULL`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource,
	).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrGrantDenied
	}
	return enabled, err
}

func (s *GrantStore) SetHabitsAccess(ctx context.Context, ownerAccountID string, binding GrantBinding, enabled bool) error {
	result, err := s.db.Exec(ctx, `
		UPDATE mcp_grants AS owner_grant SET can_read_habits = $6
		FROM account_identities AS identity
		WHERE owner_grant.account_id = $1 AND owner_grant.issuer = $2 AND owner_grant.subject = $3
		  AND owner_grant.client_id = $4 AND owner_grant.resource = $5 AND owner_grant.revoked_at IS NULL
		  AND identity.issuer = owner_grant.issuer AND identity.subject = owner_grant.subject
		  AND identity.account_id = owner_grant.account_id`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource, enabled,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrGrantDenied
	}
	return nil
}
