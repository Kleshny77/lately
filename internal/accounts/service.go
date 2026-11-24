package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	credentialBytes = 32
	challengeTTL    = 5 * time.Minute
	sessionTTL      = 24 * time.Hour
)

var ErrUnauthorized = errors.New("invalid credential")

type Identity struct {
	Issuer  string
	Subject string
	Nonce   string
}

type Verifier interface {
	Verify(context.Context, string) (Identity, error)
}

type LoginChallenge struct {
	Nonce     string    `json:"nonce"`
	ExpiresAt time.Time `json:"expires_at"`
}

type IssuedSession struct {
	AccountID   string    `json:"account_id"`
	AccessToken string    `json:"access_token"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type Service struct {
	db                 *pgxpool.Pool
	verifier           Verifier
	developmentAccount string
}

func NewService(db *pgxpool.Pool, verifier Verifier, developmentAccount string) *Service {
	return &Service{db: db, verifier: verifier, developmentAccount: developmentAccount}
}

func newSecret() string {
	var bytes [credentialBytes]byte
	// The supported Go toolchain fills the buffer or terminates on entropy failure.
	rand.Read(bytes[:])
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

func secretHash(value string) ([sha256.Size]byte, error) {
	if len(value) != base64.RawURLEncoding.EncodedLen(credentialBytes) {
		return [sha256.Size]byte{}, ErrUnauthorized
	}
	var decoded [credentialBytes]byte
	if n, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(value)); err != nil || n != len(decoded) {
		return [sha256.Size]byte{}, ErrUnauthorized
	}
	return sha256.Sum256([]byte(value)), nil
}

func (s *Service) Challenge(ctx context.Context) (LoginChallenge, error) {
	nonce := newSecret()
	digest := sha256.Sum256([]byte(nonce))
	challenge := LoginChallenge{Nonce: nonce}
	err := s.db.QueryRow(ctx, `
		WITH pruned AS (
			DELETE FROM login_challenges WHERE expires_at <= statement_timestamp()
		)
		INSERT INTO login_challenges (nonce_hash, expires_at)
		VALUES ($1, statement_timestamp() + make_interval(secs => $2))
		RETURNING expires_at`, digest[:], challengeTTL.Seconds()).Scan(&challenge.ExpiresAt)
	if err != nil {
		return LoginChallenge{}, err
	}
	challenge.ExpiresAt = challenge.ExpiresAt.UTC()
	return challenge, nil
}

func (s *Service) Login(ctx context.Context, credential string) (IssuedSession, error) {
	if credential == "" {
		return IssuedSession{}, ErrUnauthorized
	}
	identity, err := s.verifier.Verify(ctx, credential)
	if err != nil {
		return IssuedSession{}, err
	}
	if !validIdentityField(identity.Issuer, 1024) || !validIdentityField(identity.Subject, 255) {
		return IssuedSession{}, ErrUnauthorized
	}

	token := newSecret()
	digest := sha256.Sum256([]byte(token))
	session := IssuedSession{AccountID: s.developmentAccount, AccessToken: token}

	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if s.developmentAccount == "" {
			nonceHash, err := secretHash(identity.Nonce)
			if err != nil {
				return err
			}
			claim, err := tx.Exec(ctx, `DELETE FROM login_challenges
				WHERE nonce_hash=$1 AND expires_at > clock_timestamp()`, nonceHash[:])
			if err != nil {
				return err
			}
			if claim.RowsAffected() != 1 {
				return ErrUnauthorized
			}
			session.AccountID, err = accountForIdentity(ctx, tx, identity)
			if err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `INSERT INTO account_sessions (token_hash, account_id, is_development, expires_at)
			VALUES ($1, $2, $3, statement_timestamp() + make_interval(secs => $4)) RETURNING expires_at`,
			digest[:], session.AccountID, s.developmentAccount != "", sessionTTL.Seconds()).Scan(&session.ExpiresAt)
	})
	if err != nil {
		return IssuedSession{}, err
	}
	session.ExpiresAt = session.ExpiresAt.UTC()
	return session, nil
}

func validIdentityField(value string, maxBytes int) bool {
	return value != "" && len(value) <= maxBytes && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func accountForIdentity(ctx context.Context, tx pgx.Tx, identity Identity) (string, error) {
	// The pair lock lets concurrent first sign-ins share one account without leaving an unused row.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		identity.Issuer, identity.Subject); err != nil {
		return "", err
	}
	var account string
	err := tx.QueryRow(ctx, `SELECT account_id FROM account_identities WHERE issuer=$1 AND subject=$2`,
		identity.Issuer, identity.Subject).Scan(&account)
	if !errors.Is(err, pgx.ErrNoRows) {
		return account, err
	}
	if err := tx.QueryRow(ctx, `INSERT INTO accounts (id) VALUES (gen_random_uuid()::text) RETURNING id`).
		Scan(&account); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1, $2, $3)`,
		identity.Issuer, identity.Subject, account)
	return account, err
}

func (s *Service) Authenticate(ctx context.Context, token string) (string, error) {
	digest, err := secretHash(token)
	if err != nil {
		return "", err
	}
	var account string
	err = s.db.QueryRow(ctx, `SELECT account_id FROM account_sessions
		WHERE token_hash=$1 AND is_development=$2 AND revoked_at IS NULL AND expires_at > clock_timestamp()`,
		digest[:], s.developmentAccount != "").Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthorized
	}
	return account, err
}

func (s *Service) Revoke(ctx context.Context, token string) error {
	digest, err := secretHash(token)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(ctx, `UPDATE account_sessions SET revoked_at=clock_timestamp()
		WHERE token_hash=$1 AND is_development=$2 AND revoked_at IS NULL AND expires_at > clock_timestamp()`,
		digest[:], s.developmentAccount != "")
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrUnauthorized
	}
	return nil
}
