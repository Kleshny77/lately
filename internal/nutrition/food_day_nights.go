package nutrition

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

const maxFoodDayNightRevision = 1<<53 - 1

var (
	ErrFoodDayNightRevisionConflict = errors.New("food day night revision changed")
	foodDayNightZonePattern         = regexp.MustCompile(`^[A-Z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
)

type InvalidFoodDayNight struct{ Field string }

func (e InvalidFoodDayNight) Error() string { return "invalid food day night " + e.Field }

type FoodDayNight struct {
	Date     string     `json:"date"`
	Revision int64      `json:"revision"`
	StartsAt *time.Time `json:"starts_at"`
	WakesAt  *time.Time `json:"wakes_at"`
	TimeZone *string    `json:"time_zone"`
}

const selectFoodDayNight = `SELECT revision, starts_at, wakes_at, time_zone
	FROM food_day_nights WHERE account_id=$1 AND food_date=$2::text::date`

func (s *Store) GetFoodDayNight(ctx context.Context, account, date string) (FoodDayNight, error) {
	if _, err := parseFoodDayNightDate(date); err != nil {
		return FoodDayNight{}, err
	}
	return readFoodDayNight(s.db.QueryRow(ctx, selectFoodDayNight, account, date), date)
}

func (s *Store) SetFoodDayNight(ctx context.Context, account string, desired FoodDayNight) (FoodDayNight, error) {
	desired, err := normalizeFoodDayNight(desired)
	if err != nil {
		return FoodDayNight{}, err
	}
	var result FoodDayNight
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		current, err := readFoodDayNight(tx.QueryRow(ctx, selectFoodDayNight, account, desired.Date), desired.Date)
		if err != nil {
			return err
		}
		if current.Revision > 0 && sameFoodDayNight(current, desired) &&
			(desired.Revision == current.Revision || desired.Revision == current.Revision-1) {
			result = current
			return nil
		}
		if desired.Revision != current.Revision || current.Revision == maxFoodDayNightRevision {
			return ErrFoodDayNightRevisionConflict
		}
		desired.Revision++
		if _, err := tx.Exec(ctx, `INSERT INTO food_day_nights
			(account_id, food_date, revision, starts_at, wakes_at, time_zone)
			VALUES ($1, $2::text::date, $3, $4, $5, $6)
			ON CONFLICT (account_id, food_date) DO UPDATE SET revision=EXCLUDED.revision,
				starts_at=EXCLUDED.starts_at, wakes_at=EXCLUDED.wakes_at, time_zone=EXCLUDED.time_zone`,
			account, desired.Date, desired.Revision, desired.StartsAt, desired.WakesAt, desired.TimeZone); err != nil {
			return err
		}
		result = desired
		return nil
	})
	if err != nil {
		return FoodDayNight{}, err
	}
	return result, nil
}

func readFoodDayNight(row pgx.Row, date string) (FoodDayNight, error) {
	night := FoodDayNight{Date: date}
	err := row.Scan(&night.Revision, &night.StartsAt, &night.WakesAt, &night.TimeZone)
	if errors.Is(err, pgx.ErrNoRows) {
		return night, nil
	}
	if err == nil && night.StartsAt != nil {
		start := night.StartsAt.UTC()
		wake := night.WakesAt.UTC()
		night.StartsAt, night.WakesAt = &start, &wake
	}
	return night, err
}

func sameFoodDayNight(current, desired FoodDayNight) bool {
	if current.StartsAt == nil || desired.StartsAt == nil {
		return current.StartsAt == nil && desired.StartsAt == nil
	}
	return current.StartsAt.Equal(*desired.StartsAt) && current.WakesAt.Equal(*desired.WakesAt) &&
		*current.TimeZone == *desired.TimeZone
}

func parseFoodDayNightDate(value string) (time.Time, error) {
	date, err := time.Parse(time.DateOnly, value)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != value {
		return time.Time{}, InvalidFoodDayNight{Field: "date"}
	}
	return date, nil
}

func normalizeFoodDayNight(night FoodDayNight) (FoodDayNight, error) {
	date, err := parseFoodDayNightDate(night.Date)
	if err != nil {
		return FoodDayNight{}, err
	}
	if night.Revision < 0 || night.Revision > maxFoodDayNightRevision {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "revision"}
	}
	if night.StartsAt == nil && night.WakesAt == nil && night.TimeZone == nil {
		return night, nil
	}
	if night.StartsAt == nil {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "starts_at"}
	}
	if night.WakesAt == nil {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "wakes_at"}
	}
	if night.TimeZone == nil {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "time_zone"}
	}
	location, err := loadFoodDayLocation(*night.TimeZone)
	if err != nil {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "time_zone"}
	}
	start := night.StartsAt.UTC().Truncate(time.Microsecond)
	wake := night.WakesAt.UTC().Truncate(time.Microsecond)
	if !validFoodDayNightTime(start) || !start.Before(wake) {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "starts_at"}
	}
	if !validFoodDayNightTime(wake) || wake.In(location).Format(time.DateOnly) != night.Date {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "wakes_at"}
	}
	startDate := start.In(location).Format(time.DateOnly)
	if startDate != night.Date && startDate != date.AddDate(0, 0, -1).Format(time.DateOnly) {
		return FoodDayNight{}, InvalidFoodDayNight{Field: "starts_at"}
	}
	night.StartsAt, night.WakesAt = &start, &wake
	return night, nil
}

func validFoodDayNightTime(at time.Time) bool {
	return at.Year() >= 1 && at.Year() <= 9999 && !at.IsZero()
}

func loadFoodDayLocation(zone string) (*time.Location, error) {
	if len(zone) > 128 || zone == "Local" || !foodDayNightZonePattern.MatchString(zone) {
		return nil, errors.New("invalid food day time zone")
	}
	return time.LoadLocation(zone)
}
