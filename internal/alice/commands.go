package alice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"lately/internal/habits"
)

const ScopeHabitWrite = "alice:habits:write"

var (
	ErrRequestConflict = errors.New("Alice request key reused with different command fields")
	ErrInvalidTimezone = errors.New("Alice command timezone is invalid")
)

type HabitCommand struct {
	SessionID  string
	MessageID  int
	HabitName  string
	Timezone   string
	ReceivedAt time.Time
}

type HabitReceipt struct {
	HabitName string
	Date      string
}

func (s *GrantStore) RecordHabit(ctx context.Context, binding Binding, subject string, command HabitCommand) (HabitReceipt, error) {
	key := hashFields(binding.Issuer, binding.ClientID, binding.Resource, binding.SkillID, command.SessionID, strconv.Itoa(command.MessageID))
	fingerprint := hashFields(habits.NormalizeHabitNameForLookup(command.HabitName), command.Timezone)
	var receipt HabitReceipt
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// A revocation must either win before this read or wait for the command
		// and its receipt to commit. Replays hold the same grant lock.
		account, err := scanGrantAccount(tx.QueryRow(ctx, selectGrantedAccount+" FOR SHARE OF grant_row",
			binding.Issuer, subject, binding.ClientID, binding.Resource, binding.SkillID))
		if err != nil {
			return err
		}
		lockKey := sha256.Sum256(append(key[:], account...))
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary.BigEndian.Uint64(lockKey[:]))); err != nil {
			return err
		}
		var savedFingerprint []byte
		var savedDay pgtype.Date
		err = tx.QueryRow(ctx, `
			SELECT fingerprint, habit_name, completed_on FROM alice_habit_receipts
			WHERE account_id=$1 AND request_key=$2`, account, key[:]).Scan(&savedFingerprint, &receipt.HabitName, &savedDay)
		switch {
		case err == nil:
			if !bytes.Equal(savedFingerprint, fingerprint[:]) {
				return ErrRequestConflict
			}
			receipt.Date = savedDay.Time.Format(time.DateOnly)
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		day, err := commandDate(command)
		if err != nil {
			return err
		}
		var completionID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&completionID); err != nil {
			return err
		}
		habit, err := habits.RecordNamedCompletion(ctx, tx, account, command.HabitName, day, completionID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO alice_habit_receipts (account_id, request_key, fingerprint, habit_name, completed_on)
			VALUES ($1, $2, $3, $4, $5::text::date)`, account, key[:], fingerprint[:], habit.Name, day)
		receipt = HabitReceipt{HabitName: habit.Name, Date: day}
		return err
	})
	if err != nil {
		return HabitReceipt{}, err
	}
	return receipt, nil
}

func commandDate(command HabitCommand) (string, error) {
	// localtime and posixrules may resolve to machine-specific data.
	switch command.Timezone {
	case "", "Local", "localtime", "posixrules":
		return "", ErrInvalidTimezone
	}
	location, err := time.LoadLocation(command.Timezone)
	if err != nil {
		return "", ErrInvalidTimezone
	}
	return command.ReceivedAt.In(location).Format(time.DateOnly), nil
}

func hashFields(fields ...string) [sha256.Size]byte {
	// Encoding boundaries distinguishes adjacent values before hashing.
	body, _ := json.Marshal(fields)
	return sha256.Sum256(body)
}
