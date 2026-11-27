package accounts

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const telegramMiniAppIssuer = "telegram-mini-app"

// LinkTelegram links a signed launch to the owner of an active Lately session.
func (s *Service) LinkTelegram(ctx context.Context, token, rawInitData string, verifier *TelegramInitDataVerifier) error {
	if s.developmentAccount != "" {
		return ErrUnauthorized
	}
	digest, err := secretHash(token)
	if err != nil {
		return err
	}

	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var accountID string
		var sessionExpiresAt time.Time
		// A concurrent revocation updates this row and cannot pass through this lock.
		err := tx.QueryRow(ctx, `SELECT account_id, expires_at FROM account_sessions
			WHERE token_hash=$1 AND NOT is_development AND revoked_at IS NULL
				AND expires_at > clock_timestamp()
			FOR SHARE`, digest[:]).Scan(&accountID, &sessionExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnauthorized
		}
		if err != nil {
			return err
		}

		proof, err := verifier.consumeLaunch(ctx, tx, rawInitData)
		if err != nil {
			return err
		}
		if err := linkTelegramIdentity(ctx, tx, accountID, strconv.FormatInt(proof.userID, 10)); err != nil {
			return err
		}

		// Inserting or reading the identity may have waited on another transaction.
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if !sessionExpiresAt.After(now) || !telegramAuthDateFresh(proof.authSeconds, now) {
			return ErrUnauthorized
		}
		return nil
	})
}

func linkTelegramIdentity(ctx context.Context, tx pgx.Tx, accountID, subject string) error {
	insert, err := tx.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1, $2, $3)
		ON CONFLICT (issuer, subject) DO NOTHING`, telegramMiniAppIssuer, subject, accountID)
	if err != nil {
		return err
	}
	if insert.RowsAffected() == 1 {
		return nil
	}

	// Read under a new statement snapshot after a competing insert commits.
	var existingOwner string
	err = tx.QueryRow(ctx, `SELECT account_id FROM account_identities
		WHERE issuer=$1 AND subject=$2 FOR SHARE`, telegramMiniAppIssuer, subject).Scan(&existingOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if existingOwner != accountID {
		return ErrUnauthorized
	}
	return nil
}
