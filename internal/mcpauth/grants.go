package mcpauth

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	ScopeRead                = "meals:read"
	ScopeWrite               = "meals:write"
	ScopeInventoryWrite      = "inventory:write"
	ScopeHabitsRead          = "habits:read"
	ScopeWeightRead          = "health:weight:read"
	ScopeDiaryRead           = "diary:read"
	ScopeDiaryTranscriptRead = "diary:transcript:read"
)

type DiaryAccess string

const (
	DiaryAccessOff        DiaryAccess = "off"
	DiaryAccessEvents     DiaryAccess = "events"
	DiaryAccessTranscript DiaryAccess = "transcript"
)

var (
	ErrGrantDenied            = errors.New("MCP grant not available")
	ErrGrantRevoked           = errors.New("MCP grant revoked")
	ErrInvalidGrantScopes     = errors.New("invalid MCP grant scopes")
	ErrInvalidDiaryAccess     = errors.New("invalid MCP diary access")
	ErrInsufficientGrantScope = errors.New("no effective MCP grant scope")
)

// GrantBinding identifies the operator's pre-registered OAuth client and owner.
type GrantBinding struct {
	Issuer   string
	Subject  string
	ClientID string
	Resource string
}

type Grant struct {
	AccountID        string
	Scopes           []string
	CanRepeatCooking bool
}

type GrantStore struct{ db *pgxpool.Pool }

func NewGrantStore(pool *pgxpool.Pool) *GrantStore { return &GrantStore{db: pool} }

func ValidGrantSubject(subject string) bool { return validIdentifier(subject) }

// CheckOwner verifies the configured identity independently of any grants.
func (s *GrantStore) CheckOwner(ctx context.Context, accountID, issuer, subject string) error {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM account_identities
			WHERE account_id = $1 AND issuer = $2 AND subject = $3
		)`, accountID, issuer, subject).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return ErrGrantDenied
	}
	return nil
}

// Set issues a grant for the exact account identity or narrows its live scopes.
func (s *GrantStore) Set(ctx context.Context, ownerAccountID string, binding GrantBinding, scopes []string) (Grant, error) {
	read, write, inventoryWrite, err := grantScopes(scopes)
	if err != nil {
		return Grant{}, err
	}
	// PostgreSQL checks the current locked row in the conflict clause, so a
	// concurrent scope reduction or revocation cannot be undone by this write.
	var accountID string
	err = s.db.QueryRow(ctx, `
		INSERT INTO mcp_grants AS current_grant (issuer, subject, account_id, client_id, resource, can_read, can_write, can_inventory_write)
		SELECT identity.issuer, identity.subject, identity.account_id, $4, $5, $6, $7, $8
		FROM account_identities AS identity
		WHERE identity.account_id = $1 AND identity.issuer = $2 AND identity.subject = $3
		ON CONFLICT (issuer, client_id) DO UPDATE
		SET can_read = EXCLUDED.can_read, can_write = EXCLUDED.can_write,
		    can_inventory_write = EXCLUDED.can_inventory_write,
		    can_repeat_cooking = EXCLUDED.can_inventory_write AND current_grant.can_repeat_cooking
		WHERE current_grant.account_id = EXCLUDED.account_id AND current_grant.subject = EXCLUDED.subject
		  AND current_grant.resource = EXCLUDED.resource AND current_grant.revoked_at IS NULL
		  AND (NOT EXCLUDED.can_read OR current_grant.can_read)
		  AND (NOT EXCLUDED.can_write OR current_grant.can_write)
		  AND (NOT EXCLUDED.can_inventory_write OR current_grant.can_inventory_write)
		RETURNING account_id`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource, read, write, inventoryWrite,
	).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, ErrGrantDenied
	}
	if err != nil {
		return Grant{}, err
	}
	return grantWithScopes(accountID, read, write, inventoryWrite), nil
}

// DiaryAccess reads the owner's setting for the exact active binding.
func (s *GrantStore) DiaryAccess(ctx context.Context, ownerAccountID string, binding GrantBinding) (DiaryAccess, error) {
	var access DiaryAccess
	err := s.db.QueryRow(ctx, `
		SELECT owner_grant.diary_access
		FROM mcp_grants AS owner_grant
		JOIN account_identities AS identity ON identity.issuer = owner_grant.issuer
		  AND identity.subject = owner_grant.subject AND identity.account_id = owner_grant.account_id
		WHERE owner_grant.account_id = $1 AND owner_grant.issuer = $2 AND owner_grant.subject = $3
		  AND owner_grant.client_id = $4 AND owner_grant.resource = $5 AND owner_grant.revoked_at IS NULL`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource,
	).Scan(&access)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrGrantDenied
	}
	return access, err
}

// SetDiaryAccess changes diary access on an existing active grant for the owner.
func (s *GrantStore) SetDiaryAccess(ctx context.Context, ownerAccountID string, binding GrantBinding, access DiaryAccess) error {
	switch access {
	case DiaryAccessOff, DiaryAccessEvents, DiaryAccessTranscript:
	default:
		return ErrInvalidDiaryAccess
	}
	result, err := s.db.Exec(ctx, `
		UPDATE mcp_grants AS owner_grant
		SET diary_access = $6
		FROM account_identities AS identity
		WHERE owner_grant.account_id = $1 AND owner_grant.issuer = $2 AND owner_grant.subject = $3
		  AND owner_grant.client_id = $4 AND owner_grant.resource = $5 AND owner_grant.revoked_at IS NULL
		  AND identity.issuer = owner_grant.issuer AND identity.subject = owner_grant.subject
		  AND identity.account_id = owner_grant.account_id`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource, access,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrGrantDenied
	}
	return nil
}

func (s *GrantStore) Revoke(ctx context.Context, ownerAccountID string, binding GrantBinding) error {
	result, err := s.db.Exec(ctx, `
		UPDATE mcp_grants AS owner_grant
		SET revoked_at = COALESCE(owner_grant.revoked_at, clock_timestamp())
		FROM account_identities AS identity
		WHERE owner_grant.account_id = $1 AND owner_grant.issuer = $2 AND owner_grant.subject = $3
		  AND owner_grant.client_id = $4 AND owner_grant.resource = $5
		  AND identity.issuer = owner_grant.issuer AND identity.subject = owner_grant.subject
		  AND identity.account_id = owner_grant.account_id`,
		ownerAccountID, binding.Issuer, binding.Subject, binding.ClientID, binding.Resource,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrGrantDenied
	}
	return nil
}

// Resolve reads the current grant for a verified principal and intersects the scopes.
func (s *GrantStore) Resolve(ctx context.Context, resource string, principal Principal) (Grant, error) {
	var accountID string
	var read, write, inventoryWrite, habitsRead, weightRead, repeatCooking, revoked bool
	var diaryAccess DiaryAccess
	err := s.db.QueryRow(ctx, `
		SELECT owner_grant.account_id, owner_grant.can_read, owner_grant.can_write, owner_grant.can_inventory_write,
		       owner_grant.revoked_at IS NOT NULL, owner_grant.diary_access, owner_grant.can_read_habits,
		       owner_grant.can_read_weight, owner_grant.can_repeat_cooking
		FROM mcp_grants AS owner_grant
		JOIN account_identities AS identity ON identity.issuer = owner_grant.issuer
		  AND identity.subject = owner_grant.subject AND identity.account_id = owner_grant.account_id
		WHERE owner_grant.issuer = $1 AND owner_grant.subject = $2
		  AND owner_grant.client_id = $3 AND owner_grant.resource = $4`,
		principal.Issuer, principal.Subject, principal.ClientID, resource,
	).Scan(&accountID, &read, &write, &inventoryWrite, &revoked, &diaryAccess, &habitsRead, &weightRead, &repeatCooking)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, ErrGrantDenied
	}
	if err != nil {
		return Grant{}, err
	}
	if revoked {
		return Grant{}, ErrGrantRevoked
	}

	grant := grantWithScopes(
		accountID,
		read && slices.Contains(principal.Scopes, ScopeRead),
		write && slices.Contains(principal.Scopes, ScopeWrite),
		inventoryWrite && slices.Contains(principal.Scopes, ScopeInventoryWrite),
	)
	grant.CanRepeatCooking = repeatCooking && slices.Contains(grant.Scopes, ScopeInventoryWrite)
	if (diaryAccess == DiaryAccessEvents || diaryAccess == DiaryAccessTranscript) && slices.Contains(principal.Scopes, ScopeDiaryRead) {
		grant.Scopes = append(grant.Scopes, ScopeDiaryRead)
		if diaryAccess == DiaryAccessTranscript && slices.Contains(principal.Scopes, ScopeDiaryTranscriptRead) {
			grant.Scopes = append(grant.Scopes, ScopeDiaryTranscriptRead)
		}
	}
	if habitsRead && slices.Contains(principal.Scopes, ScopeHabitsRead) {
		grant.Scopes = append(grant.Scopes, ScopeHabitsRead)
	}
	if weightRead && slices.Contains(principal.Scopes, ScopeWeightRead) {
		grant.Scopes = append(grant.Scopes, ScopeWeightRead)
	}
	if len(grant.Scopes) == 0 {
		return Grant{}, ErrInsufficientGrantScope
	}
	return grant, nil
}

func grantScopes(scopes []string) (read, write, inventoryWrite bool, err error) {
	if len(scopes) == 0 || len(scopes) > 3 {
		return false, false, false, ErrInvalidGrantScopes
	}
	for _, scope := range scopes {
		switch scope {
		case ScopeRead:
			if read {
				return false, false, false, ErrInvalidGrantScopes
			}
			read = true
		case ScopeWrite:
			if write {
				return false, false, false, ErrInvalidGrantScopes
			}
			write = true
		case ScopeInventoryWrite:
			if inventoryWrite {
				return false, false, false, ErrInvalidGrantScopes
			}
			inventoryWrite = true
		default:
			return false, false, false, ErrInvalidGrantScopes
		}
	}
	return read, write, inventoryWrite, nil
}

func grantWithScopes(accountID string, read, write, inventoryWrite bool) Grant {
	grant := Grant{AccountID: accountID}
	if read {
		grant.Scopes = append(grant.Scopes, ScopeRead)
	}
	if write {
		grant.Scopes = append(grant.Scopes, ScopeWrite)
	}
	if inventoryWrite {
		grant.Scopes = append(grant.Scopes, ScopeInventoryWrite)
	}
	return grant
}
