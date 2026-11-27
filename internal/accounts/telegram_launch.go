package accounts

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

const telegramLaunchPruneLimit = 64

// Consume verifies and claims a Telegram launch in the caller's transaction.
// The caller must save the authorized operation in the same transaction and commit it.
func (v *TelegramInitDataVerifier) Consume(ctx context.Context, tx pgx.Tx, rawInitData string) (int64, error) {
	proof, err := v.consumeLaunch(ctx, tx, rawInitData)
	if err != nil {
		return 0, err
	}
	return proof.userID, nil
}

func (v *TelegramInitDataVerifier) consumeLaunch(ctx context.Context, tx pgx.Tx, rawInitData string) (telegramLaunchProof, error) {
	proof, ok := v.verifyLaunch(rawInitData)
	if !ok || proof.authSeconds > math.MaxInt64-telegramMaxAgeSeconds {
		return telegramLaunchProof{}, ErrUnauthorized
	}
	if tx == nil {
		return telegramLaunchProof{}, errors.New("telegram launch requires a transaction")
	}

	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return telegramLaunchProof{}, err
	}
	if !telegramAuthDateFresh(proof.authSeconds, now) {
		return telegramLaunchProof{}, ErrUnauthorized
	}

	// Keep records at their inclusive expiry boundary and avoid locking another
	// transaction's pruning batch.
	if _, err := tx.Exec(ctx, `
		WITH expired AS (
			SELECT fingerprint FROM telegram_launches
			WHERE expires_at < statement_timestamp()
			ORDER BY expires_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM telegram_launches AS launches
		USING expired WHERE launches.fingerprint=expired.fingerprint`, telegramLaunchPruneLimit); err != nil {
		return telegramLaunchProof{}, err
	}

	fingerprint := sha256.Sum256(proof.verifiedHash[:])
	expiresAt := time.Unix(proof.authSeconds+telegramMaxAgeSeconds, 0).UTC()
	err := tx.QueryRow(ctx, `
		INSERT INTO telegram_launches (fingerprint, expires_at) VALUES ($1, $2)
		ON CONFLICT (fingerprint) DO NOTHING
		RETURNING clock_timestamp()`, fingerprint[:], expiresAt).Scan(&now)
	if errors.Is(err, pgx.ErrNoRows) {
		return telegramLaunchProof{}, ErrUnauthorized
	}
	if err != nil {
		return telegramLaunchProof{}, err
	}
	// A competing insert may have delayed this claim until after expiry.
	if !telegramAuthDateFresh(proof.authSeconds, now) {
		if _, err := tx.Exec(ctx, "DELETE FROM telegram_launches WHERE fingerprint=$1", fingerprint[:]); err != nil {
			return telegramLaunchProof{}, err
		}
		return telegramLaunchProof{}, ErrUnauthorized
	}
	return proof, nil
}
