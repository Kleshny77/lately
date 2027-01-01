package nutrition

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

var (
	ErrInvalidMealHistoryImport = errors.New("invalid meal history import")
	mealHistoryUnixPattern      = regexp.MustCompile(`^(0|[1-9][0-9]{0,11})(\.[0-9]{1,324})?$`)
	mealHistoryGramsPattern     = regexp.MustCompile(`(?i)^([0-9]+)(?:[.,]0+)?[\s\p{Z}\x{0085}]*[gг]$`)
	mealHistoryProteinPattern   = regexp.MustCompile(`^[+-]?[0-9]+(?:[.,][0-9]+)?(?:[eE][+-]?[0-9]{1,3})?$`)
)

type MealHistoryImport struct {
	SourceRecordID string                `json:"source_record_id"`
	Revisions      []MealHistoryRevision `json:"revisions"`
}

type MealHistoryRevision struct {
	SourceRevisionID string    `json:"source_revision_id"`
	Reason           string    `json:"reason"`
	SourceUnix       string    `json:"source_unix"`
	ChangedAt        time.Time `json:"changed_at"`
	Active           bool      `json:"active"`
	Date             string    `json:"date"`
	Name             string    `json:"name"`
	Grams            int       `json:"grams"`
	ProteinMgPer100g *int      `json:"protein_mg_per_100g"`
	SourceRaw        []string  `json:"source_raw"`
}

type mealHistorySource struct {
	SourceRecordID   string   `json:"source_record_id"`
	SourceRevisionID string   `json:"source_revision_id"`
	Reason           string   `json:"reason"`
	SourceUnix       string   `json:"source_unix"`
	SourceRaw        []string `json:"source_raw"`
	Active           bool     `json:"active"`
}

// ImportMealHistory copies one native meal's initial, edited and hidden states as a unit.
func (s *Store) ImportMealHistory(ctx context.Context, account string, plan MealHistoryImport) (Meal, error) {
	if err := validateMealHistoryImport(plan); err != nil {
		return Meal{}, err
	}
	fingerprint, err := mealOperationFingerprint("import_meal_history", plan)
	if err != nil {
		return Meal{}, err
	}
	// Share the simple import's key so a prior flat import stops this import.
	operation := fmt.Sprintf("prime-meal-%x", sha256.Sum256([]byte(plan.SourceRecordID)))

	var result Meal
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		previous, err := readMealOperation[Meal](ctx, tx, account, operation, fingerprint)
		if !errors.Is(err, pgx.ErrNoRows) {
			result = previous
			return err
		}

		baseline, hidden := plan.Revisions[0], plan.Revisions[2]
		result, err = readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, recorded_at, grams, protein_mg_per_100g, revision, deleted_at)
			VALUES ($1,$2,$3::text::date,$4,$5,$6,$7,$8) RETURNING `+mealColumns,
			account, hidden.Name, hidden.Date, baseline.ChangedAt, hidden.Grams, hidden.ProteinMgPer100g,
			len(plan.Revisions), hidden.ChangedAt))
		if err != nil {
			return err
		}
		if err := insertMealHistoryRevisions(ctx, tx, account, plan, result); err != nil {
			return err
		}
		response, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO meal_operations (account_id, operation_id, fingerprint, response) VALUES ($1,$2,$3,$4)`,
			account, operation, fingerprint[:], response); err != nil {
			return err
		}
		// Only the final hidden state belongs in the live sync journal.
		return recordChange(ctx, tx, account, result.ID, syncDelete, nil)
	})
	if err != nil {
		return Meal{}, err
	}
	return result, nil
}

func insertMealHistoryRevisions(ctx context.Context, tx pgx.Tx, account string, plan MealHistoryImport, current Meal) error {
	for index, revision := range plan.Revisions {
		meal := Meal{
			ID: current.ID, Name: revision.Name, Date: revision.Date, RecordedAt: current.RecordedAt,
			Grams: revision.Grams, ProteinMgPer100g: revision.ProteinMgPer100g, Revision: int64(index + 1),
		}
		if meal.ProteinMgPer100g != nil {
			protein := int(measuredProtein(meal.Grams, *meal.ProteinMgPer100g))
			meal.ProteinMg = &protein
		}
		snapshot, err := json.Marshal(struct {
			Meal
			HistoryImport mealHistorySource `json:"history_import"`
		}{
			Meal: meal,
			HistoryImport: mealHistorySource{
				SourceRecordID: plan.SourceRecordID, SourceRevisionID: revision.SourceRevisionID,
				Reason: revision.Reason, SourceUnix: revision.SourceUnix, SourceRaw: revision.SourceRaw, Active: revision.Active,
			},
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO meal_revisions (account_id, meal_id, revision, recorded_at, snapshot)
			VALUES ($1,$2,$3,$4,$5)`, account, current.ID, meal.Revision, revision.ChangedAt, snapshot); err != nil {
			return err
		}
	}
	return nil
}

func validateMealHistoryImport(plan MealHistoryImport) error {
	if !validMealHistoryText(plan.SourceRecordID, 200) || len(plan.Revisions) != 3 {
		return ErrInvalidMealHistoryImport
	}
	base, edit, hide := plan.Revisions[0], plan.Revisions[1], plan.Revisions[2]
	if !base.Active || !edit.Active || hide.Active || base.SourceRevisionID != "" || base.Reason != "" ||
		edit.SourceRevisionID == hide.SourceRevisionID || !validMealHistoryText(edit.SourceRevisionID, 200) ||
		!validMealHistoryText(hide.SourceRevisionID, 200) || !validMealHistoryText(edit.Reason, 1000) ||
		!validMealHistoryText(hide.Reason, 1000) {
		return ErrInvalidMealHistoryImport
	}
	var previousUnix *big.Rat
	var previousID string
	for index, revision := range plan.Revisions {
		unix := mealHistoryUnix(revision.SourceUnix, revision.ChangedAt)
		if unix == nil || !validMealHistoryProjection(revision) {
			return fmt.Errorf("%w: revision %d", ErrInvalidMealHistoryImport, index+1)
		}
		if previousUnix != nil {
			order := unix.Cmp(previousUnix)
			if order < 0 || (order == 0 && revision.SourceRevisionID <= previousID) {
				return fmt.Errorf("%w: source revision order", ErrInvalidMealHistoryImport)
			}
		}
		previousUnix, previousID = unix, revision.SourceRevisionID
	}
	if edit.Grams == base.Grams || !slices.Equal(base.SourceRaw[:4], edit.SourceRaw[:4]) ||
		base.SourceRaw[5] != edit.SourceRaw[5] || !slices.Equal(base.SourceRaw[7:], edit.SourceRaw[7:]) ||
		!slices.Equal(edit.SourceRaw, hide.SourceRaw) || !reflect.DeepEqual(edit.ProteinMgPer100g, hide.ProteinMgPer100g) {
		return fmt.Errorf("%w: source revision transition", ErrInvalidMealHistoryImport)
	}
	return nil
}

func validMealHistoryText(value string, maxRunes int) bool {
	return value != "" && strings.TrimSpace(value) == value && utf8.ValidString(value) &&
		utf8.RuneCountInString(value) <= maxRunes && !strings.ContainsRune(value, 0)
}

func mealHistoryUnix(source string, changedAt time.Time) *big.Rat {
	_, offset := changedAt.Zone()
	if offset != 0 || changedAt.Year() < 1 || changedAt.Year() > 9999 || !mealHistoryUnixPattern.MatchString(source) {
		return nil
	}
	seconds, ok := new(big.Rat).SetString(source)
	if !ok {
		return nil
	}
	scaled := new(big.Rat).Mul(seconds, big.NewRat(time.Second.Microseconds(), 1))
	// The source planner floors the decimal timestamp to PostgreSQL's precision.
	micros := new(big.Int).Div(scaled.Num(), scaled.Denom())
	if !micros.IsInt64() || !time.UnixMicro(micros.Int64()).Equal(changedAt) {
		return nil
	}
	return seconds
}

func validMealHistoryProjection(revision MealHistoryRevision) bool {
	raw := revision.SourceRaw
	if len(raw) != 11 || !validRepeatMealDate(revision.Date) || !validMealHistoryText(revision.Name, 160) ||
		raw[0] != revision.Date || strings.TrimSpace(raw[3]) != revision.Name ||
		raw[5] != "" || raw[7] != "" || raw[8] != "" {
		return false
	}
	for _, value := range raw {
		if !utf8.ValidString(value) || utf8.RuneCountInString(value) > 8000 || strings.ContainsRune(value, 0) {
			return false
		}
	}
	grams := mealHistoryGramsPattern.FindStringSubmatch(strings.TrimSpace(raw[4]))
	if grams == nil || revision.Grams < 1 || revision.Grams > 100000 {
		return false
	}
	quotedGrams, err := strconv.Atoi(strings.TrimLeft(grams[1], "0"))
	if err != nil || quotedGrams != revision.Grams {
		return false
	}
	density := revision.ProteinMgPer100g
	if density == nil {
		return raw[6] == ""
	}
	protein := strings.TrimSpace(raw[6])
	if *density < 0 || *density > 100000 || !mealHistoryProteinPattern.MatchString(protein) {
		return false
	}
	gramsOfProtein, ok := new(big.Rat).SetString(strings.ReplaceAll(protein, ",", "."))
	if !ok {
		return false
	}
	milligrams := gramsOfProtein.Mul(gramsOfProtein, big.NewRat(1000, 1))
	return milligrams.Cmp(big.NewRat(measuredProtein(revision.Grams, *density), 1)) == 0
}
