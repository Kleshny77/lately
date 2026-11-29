package alice

import (
	"context"
	_ "embed"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const schemaLockID int64 = 7351201906883144
const ScopeInvoke = "alice:invoke"

var ErrGrantDenied = errors.New("Alice grant not available")

type Binding struct {
	Issuer   string
	ClientID string
	Resource string
	SkillID  string
}

type GrantStore struct{ db *pgxpool.Pool }

func NewGrantStore(db *pgxpool.Pool) *GrantStore { return &GrantStore{db: db} }

func (s *GrantStore) Migrate(ctx context.Context) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, schemaLockID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

// SetEnabled changes consent for the owner and the configured skill binding.
func (s *GrantStore) SetEnabled(ctx context.Context, account string, binding Binding, enabled bool) error {
	result, err := s.db.Exec(ctx, `
		INSERT INTO alice_grants (account_id, issuer, client_id, resource, skill_id, enabled)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE EXISTS (SELECT 1 FROM account_identities WHERE account_id=$1 AND issuer=$2)
		ON CONFLICT (account_id, issuer, client_id, resource, skill_id)
		DO UPDATE SET enabled=EXCLUDED.enabled`,
		account, binding.Issuer, binding.ClientID, binding.Resource, binding.SkillID, enabled,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrGrantDenied
	}
	return nil
}

// Resolve reads consent and maps a verified subject to its current account.
func (s *GrantStore) Resolve(ctx context.Context, binding Binding, subject string) (string, error) {
	return scanGrantAccount(s.db.QueryRow(ctx, selectGrantedAccount,
		binding.Issuer, subject, binding.ClientID, binding.Resource, binding.SkillID))
}

const selectGrantedAccount = `
	SELECT identity.account_id
	FROM account_identities AS identity
	JOIN alice_grants AS grant_row ON grant_row.account_id = identity.account_id AND grant_row.issuer = identity.issuer
	WHERE identity.issuer=$1 AND identity.subject=$2 AND grant_row.client_id=$3 AND grant_row.resource=$4
	  AND grant_row.skill_id=$5 AND grant_row.enabled`

func scanGrantAccount(row pgx.Row) (string, error) {
	var account string
	err := row.Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrGrantDenied
	}
	return account, err
}

// ValidProtocolID accepts opaque ASCII identifiers without spaces or controls.
func ValidProtocolID(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for i := range len(value) {
		if value[i] < '!' || value[i] > '~' {
			return false
		}
	}
	return true
}
