package habits

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrInvalidParts        = errors.New("a compound habit needs at least two distinct valid part names")
	ErrCompoundHabit       = errors.New("compound habit uses its fixed parts")
	ErrNotCompoundHabit    = errors.New("habit is not compound")
	ErrBeforeCompoundStart = errors.New("habit completion day precedes the compound habit start")
	ErrInvalidHabitID      = errors.New("habit ID must be a UUID")
	ErrHabitIDReused       = errors.New("habit ID was already used for a different habit")
)

type Part struct {
	ID   string
	Name string
}

type CompoundHabit struct {
	Habit
	StartDay string
	Parts    []Part
}

type PartProgress struct {
	Part
	Completed bool
}

type CompoundProgress struct {
	Progress
	Parts []PartProgress
}

// CreateCompoundHabit saves the habit and its ordered, fixed parts atomically.
func (s *Store) CreateCompoundHabit(ctx context.Context, account, name, startDay string, partNames []string) (CompoundHabit, error) {
	habit, _, err := s.createCompoundHabit(ctx, account, pgtype.UUID{}, name, startDay, partNames)
	return habit, err
}

// CreateCompoundHabitWithID creates a habit or returns the original matching habit and part IDs.
func (s *Store) CreateCompoundHabitWithID(ctx context.Context, account, habitID, name, startDay string, partNames []string) (CompoundHabit, bool, error) {
	var id pgtype.UUID
	if err := id.Scan(habitID); err != nil || !id.Valid || !strings.EqualFold(id.String(), habitID) {
		return CompoundHabit{}, false, ErrInvalidHabitID
	}
	return s.createCompoundHabit(ctx, account, id, name, startDay, partNames)
}

func (s *Store) createCompoundHabit(ctx context.Context, account string, clientID pgtype.UUID, name, startDay string, partNames []string) (CompoundHabit, bool, error) {
	name, err := habitName(name)
	if err != nil {
		return CompoundHabit{}, false, err
	}
	start, err := calendarDay(startDay)
	if err != nil {
		return CompoundHabit{}, false, err
	}
	names, err := normalizedPartNames(partNames)
	if err != nil {
		return CompoundHabit{}, false, err
	}

	habit := CompoundHabit{Habit: Habit{Name: name}, StartDay: startDay}
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var id pgtype.UUID
		var err error
		if clientID.Valid {
			err = tx.QueryRow(ctx, `
				INSERT INTO habits (account_id, id, name, compound_from)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (account_id, id) DO NOTHING
				RETURNING id`, account, clientID, name, start).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				// A fresh statement sees the committed parts after a concurrent insert.
				habit.ID = clientID.String()
				habit.Parts, err = matchingCompoundParts(ctx, tx, account, clientID, name, start, names)
				return err
			}
		} else {
			err = tx.QueryRow(ctx, `
				INSERT INTO habits (account_id, name, compound_from)
				VALUES ($1, $2, $3) RETURNING id`, account, name, start).Scan(&id)
		}
		if err != nil {
			return err
		}
		created = true
		habit.ID = id.String()
		rows, err := tx.Query(ctx, `
			WITH inserted AS (
				INSERT INTO habit_parts (account_id, habit_id, position, name)
				SELECT $1::text, $2::uuid, part.position::integer, part.name
				FROM unnest($3::text[]) WITH ORDINALITY AS part(name, position)
				RETURNING id, name, position
			)
			SELECT id::text, name FROM inserted ORDER BY position`, account, id, names)
		if err != nil {
			return err
		}
		habit.Parts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Part])
		return err
	})
	if err != nil {
		return CompoundHabit{}, false, err
	}
	return habit, created, nil
}

func matchingCompoundParts(ctx context.Context, tx pgx.Tx, account string, habitID pgtype.UUID, name string, start pgtype.Date, names []string) ([]Part, error) {
	rows, err := tx.Query(ctx, `
		SELECT part.id::text, part.name
		FROM habits AS habit
		JOIN habit_parts AS part ON (part.account_id, part.habit_id) = (habit.account_id, habit.id)
		WHERE habit.account_id = $1 AND habit.id = $2 AND habit.name COLLATE "C" = $3 AND habit.compound_from = $4
		ORDER BY part.position`, account, habitID, name, start)
	if err != nil {
		return nil, err
	}
	parts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Part])
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(parts, names, func(part Part, name string) bool { return part.Name == name }) {
		return nil, ErrHabitIDReused
	}
	return parts, nil
}

func normalizedPartNames(input []string) ([]string, error) {
	if len(input) < 2 {
		return nil, ErrInvalidParts
	}
	names := make([]string, 0, len(input))
	seen := make(map[string]struct{}, len(input))
	for _, raw := range input {
		name, err := habitName(raw)
		if err != nil {
			return nil, ErrInvalidParts
		}
		if _, exists := seen[name]; exists {
			return nil, ErrInvalidParts
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

// RecordPartCompletion marks one owned part for day and reports whether it was new.
func (s *Store) RecordPartCompletion(ctx context.Context, account, habitID, partID, day string) (bool, error) {
	id, date, err := habitDay(habitID, day)
	if err != nil {
		return false, err
	}
	var part pgtype.UUID
	if err := part.Scan(partID); err != nil || !part.Valid {
		return false, ErrNotFound
	}

	var started *bool
	var created bool
	err = s.db.QueryRow(ctx, `
		WITH target AS (
			SELECT part.account_id, part.habit_id, part.id, habit.compound_from <= $4::date AS started
			FROM habit_parts AS part
			JOIN habits AS habit ON (habit.account_id, habit.id) = (part.account_id, part.habit_id)
			WHERE part.account_id = $1 AND part.habit_id = $2 AND part.id = $3
		), inserted AS (
			INSERT INTO habit_part_completions (account_id, habit_id, part_id, completed_on)
			SELECT account_id, habit_id, id, $4::date FROM target WHERE started
			ON CONFLICT (account_id, habit_id, part_id, completed_on) DO NOTHING
			RETURNING 1
		)
		SELECT started, EXISTS (SELECT 1 FROM inserted) FROM target`,
		account, id, part, date).Scan(&started, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if started == nil {
		return false, ErrNotCompoundHabit
	}
	if !*started {
		return false, ErrBeforeCompoundStart
	}
	return created, nil
}

// CompoundProgress reads the ordered part states and derives totals from that same snapshot.
func (s *Store) CompoundProgress(ctx context.Context, account, habitID, day string) (CompoundProgress, error) {
	id, date, err := habitDay(habitID, day)
	if err != nil {
		return CompoundProgress{}, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT habit.compound_from IS NOT NULL, COALESCE(habit.compound_from <= $3, false),
			part.id::text, COALESCE(part.name, ''), completion.part_id IS NOT NULL
		FROM habits AS habit
		LEFT JOIN habit_parts AS part ON (part.account_id, part.habit_id) = (habit.account_id, habit.id)
		LEFT JOIN habit_part_completions AS completion
			ON (completion.account_id, completion.habit_id, completion.part_id) = (part.account_id, part.habit_id, part.id)
			AND completion.completed_on = $3 AND habit.compound_from <= $3
		WHERE habit.account_id = $1 AND habit.id = $2
		ORDER BY part.position`, account, id, date)
	if err != nil {
		return CompoundProgress{}, err
	}
	defer rows.Close()
	var progress CompoundProgress
	var found, started bool
	for rows.Next() {
		var compound bool
		var partID *string
		var part PartProgress
		if err := rows.Scan(&compound, &started, &partID, &part.Name, &part.Completed); err != nil {
			return CompoundProgress{}, err
		}
		if !compound {
			return CompoundProgress{}, ErrNotCompoundHabit
		}
		found = true
		if partID != nil {
			part.ID = *partID
			progress.Parts = append(progress.Parts, part)
			if part.Completed {
				progress.CompletedCount++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return CompoundProgress{}, err
	}
	if !found {
		return CompoundProgress{}, ErrNotFound
	}
	if started {
		progress.Goal = new(len(progress.Parts))
	}
	return progress, nil
}
