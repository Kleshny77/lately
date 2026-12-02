package nutrition

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrFoodDaySettingsNotFound = errors.New("food day settings not found")
	ErrFoodDayTimeZoneRequired = errors.New("food day time zone required")
	ErrFoodDayBoundaryConflict = errors.New("food day boundary revision conflict")
	ErrFoodDayBoundaryOrder    = errors.New("food day boundaries must be chronological")
)

type InvalidFoodDayInput struct{ Field string }

func (err InvalidFoodDayInput) Error() string { return "invalid food day " + err.Field }

type FoodDaySettings struct {
	TimeZone string  `json:"time_zone"`
	Bedtime  *string `json:"bedtime"`
}

type FoodDayBoundary struct {
	Date     string     `json:"date"`
	Revision int64      `json:"revision"`
	StartsAt *time.Time `json:"starts_at"`
	TimeZone *string    `json:"time_zone"`
}

const MaxFoodDayBoundaryRevision = 1<<53 - 1

var foodDayZoneName = regexp.MustCompile(`^[A-Z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

func parseFoodDayDate(date string) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil || day.Year() < 1 || day.Format(time.DateOnly) != date {
		return time.Time{}, InvalidFoodDayInput{Field: "date"}
	}
	return day, nil
}

func loadFoodDayTimeZone(name string) (*time.Location, error) {
	// Local follows the server environment and is unsuitable for account settings.
	if name == "Local" || len(name) > 128 || !foodDayZoneName.MatchString(name) {
		return nil, InvalidFoodDayInput{Field: "time_zone"}
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return nil, InvalidFoodDayInput{Field: "time_zone"}
	}
	return location, nil
}

func foodDayFallback(settings FoodDaySettings) (FoodDayBoundaryRule, error) {
	location, err := loadFoodDayTimeZone(settings.TimeZone)
	if err != nil {
		return FoodDayBoundaryRule{}, err
	}
	rule := FoodDayBoundaryRule{Location: location}
	if settings.Bedtime != nil {
		const clockFormat = "15:04"
		bedtime, err := time.Parse(clockFormat, *settings.Bedtime)
		if err != nil || bedtime.Format(clockFormat) != *settings.Bedtime {
			return FoodDayBoundaryRule{}, InvalidFoodDayInput{Field: "bedtime"}
		}
		rule.Bedtime = &FoodDayBedtime{Hour: bedtime.Hour(), Minute: bedtime.Minute()}
	}
	return rule, nil
}

func (s *Store) FoodDaySettings(ctx context.Context, account string) (FoodDaySettings, error) {
	return readFoodDaySettings(ctx, s.db, account)
}

func readFoodDaySettings(ctx context.Context, db queryRower, account string) (FoodDaySettings, error) {
	var settings FoodDaySettings
	err := db.QueryRow(ctx, `SELECT time_zone, bedtime FROM food_day_settings WHERE account_id=$1`, account).
		Scan(&settings.TimeZone, &settings.Bedtime)
	if errors.Is(err, pgx.ErrNoRows) {
		return FoodDaySettings{}, ErrFoodDaySettingsNotFound
	}
	return settings, err
}

func (s *Store) SaveFoodDaySettings(ctx context.Context, account string, settings FoodDaySettings) error {
	fallback, err := foodDayFallback(settings)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockFoodDayAccount(ctx, tx, account); err != nil {
			return err
		}
		boundaries, err := collectFoodDayBoundaries(tx.Query(ctx, `
			SELECT to_char(food_date,'YYYY-MM-DD'), revision, starts_at, time_zone
			FROM food_day_boundaries WHERE account_id=$1 AND starts_at IS NOT NULL`, account))
		if err != nil {
			return err
		}
		// A settings change can change either fallback adjacent to a confirmed night.
		for date := range boundaries {
			day, err := parseFoodDayDate(date)
			if err != nil {
				return err
			}
			if err := validateFoodDayNeighbors(day, fallback, boundaries); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO food_day_settings (account_id, time_zone, bedtime) VALUES ($1, $2, $3)
			ON CONFLICT (account_id) DO UPDATE SET time_zone=EXCLUDED.time_zone, bedtime=EXCLUDED.bedtime
			WHERE (food_day_settings.time_zone, food_day_settings.bedtime)
				IS DISTINCT FROM (EXCLUDED.time_zone, EXCLUDED.bedtime)`, account, settings.TimeZone, settings.Bedtime)
		return err
	})
}

func (s *Store) FoodDayBoundary(ctx context.Context, account, date string) (FoodDayBoundary, error) {
	if _, err := parseFoodDayDate(date); err != nil {
		return FoodDayBoundary{}, err
	}
	boundary := FoodDayBoundary{Date: date}
	err := s.db.QueryRow(ctx, `SELECT revision, starts_at, time_zone FROM food_day_boundaries
		WHERE account_id=$1 AND food_date=$2::text::date`, account, date).
		Scan(&boundary.Revision, &boundary.StartsAt, &boundary.TimeZone)
	if errors.Is(err, pgx.ErrNoRows) {
		return boundary, nil
	}
	if boundary.StartsAt != nil {
		boundary.StartsAt = new(boundary.StartsAt.UTC())
	}
	return boundary, err
}

func (s *Store) SaveFoodDayBoundary(ctx context.Context, account string, input FoodDayBoundary) (FoodDayBoundary, error) {
	day, err := parseFoodDayDate(input.Date)
	if err != nil {
		return FoodDayBoundary{}, err
	}
	input, err = normalizeFoodDayBoundary(day, input)
	if err != nil {
		return FoodDayBoundary{}, err
	}
	var result FoodDayBoundary
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockFoodDayAccount(ctx, tx, account); err != nil {
			return err
		}
		previous := day.AddDate(0, 0, -1)
		if previous.Year() < 1 {
			previous = day
		}
		boundaries, err := foodDayBoundaries(ctx, tx, account, previous, day.AddDate(0, 0, 1))
		if err != nil {
			return err
		}
		current := boundaries[input.Date]
		if current.Revision > 0 && sameFoodDayBoundary(current, input) &&
			(current.Revision == input.Revision || current.Revision-1 == input.Revision) {
			input.Revision = current.Revision
			result = input
			return nil
		}
		if current.Revision != input.Revision || current.Revision == MaxFoodDayBoundaryRevision {
			return ErrFoodDayBoundaryConflict
		}
		input.Revision++
		if input.StartsAt != nil {
			fallback, err := accountFoodDayFallback(ctx, tx, account)
			if err != nil {
				return err
			}
			boundaries[input.Date] = input
			if err := validateFoodDayNeighbors(day, fallback, boundaries); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO food_day_boundaries (account_id, food_date, revision, starts_at, time_zone)
			VALUES ($1, $2::text::date, $3, $4, $5) ON CONFLICT (account_id, food_date)
			DO UPDATE SET revision=EXCLUDED.revision, starts_at=EXCLUDED.starts_at, time_zone=EXCLUDED.time_zone`,
			account, input.Date, input.Revision, input.StartsAt, input.TimeZone)
		result = input
		return err
	})
	if err != nil {
		return FoodDayBoundary{}, err
	}
	return result, nil
}

func normalizeFoodDayBoundary(day time.Time, input FoodDayBoundary) (FoodDayBoundary, error) {
	if input.Revision < 0 || input.Revision > MaxFoodDayBoundaryRevision {
		return FoodDayBoundary{}, InvalidFoodDayInput{Field: "revision"}
	}
	if (input.StartsAt == nil) != (input.TimeZone == nil) {
		return FoodDayBoundary{}, InvalidFoodDayInput{Field: "time_zone"}
	}
	if input.StartsAt == nil {
		return input, nil
	}
	zone, err := loadFoodDayTimeZone(*input.TimeZone)
	if err != nil {
		return FoodDayBoundary{}, err
	}
	localDate := input.StartsAt.In(zone).Format(time.DateOnly)
	start := ceilMealTimestamp(input.StartsAt.UTC())
	if input.StartsAt.IsZero() || start.Year() < 1 || start.Year() > 9999 ||
		(localDate != input.Date && localDate != day.AddDate(0, 0, -1).Format(time.DateOnly)) {
		return FoodDayBoundary{}, InvalidFoodDayInput{Field: "starts_at"}
	}
	input.StartsAt = &start
	return input, nil
}

func sameFoodDayBoundary(a, b FoodDayBoundary) bool {
	if a.StartsAt == nil || b.StartsAt == nil {
		return a.StartsAt == nil && b.StartsAt == nil
	}
	return a.StartsAt.Equal(*b.StartsAt) && *a.TimeZone == *b.TimeZone
}

func lockFoodDayAccount(ctx context.Context, tx pgx.Tx, account string) error {
	// Serialize changes to settings and all adjacent boundaries for this account.
	var locked string
	return tx.QueryRow(ctx, `SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE`, account).Scan(&locked)
}

func accountFoodDayFallback(ctx context.Context, db queryRower, account string) (FoodDayBoundaryRule, error) {
	settings, err := readFoodDaySettings(ctx, db, account)
	if errors.Is(err, ErrFoodDaySettingsNotFound) {
		return FoodDayBoundaryRule{}, ErrFoodDayTimeZoneRequired
	}
	if err != nil {
		return FoodDayBoundaryRule{}, err
	}
	return foodDayFallback(settings)
}

func foodDayBoundaries(ctx context.Context, tx pgx.Tx, account string, from, through time.Time) (map[string]FoodDayBoundary, error) {
	return collectFoodDayBoundaries(tx.Query(ctx, `
		SELECT to_char(food_date,'YYYY-MM-DD'), revision, starts_at, time_zone
		FROM food_day_boundaries WHERE account_id=$1 AND food_date BETWEEN $2::text::date AND $3::text::date`,
		account, from.Format(time.DateOnly), through.Format(time.DateOnly)))
}

func collectFoodDayBoundaries(rows pgx.Rows, err error) (map[string]FoodDayBoundary, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	boundaries := make(map[string]FoodDayBoundary)
	for rows.Next() {
		var boundary FoodDayBoundary
		if err := rows.Scan(&boundary.Date, &boundary.Revision, &boundary.StartsAt, &boundary.TimeZone); err != nil {
			return nil, err
		}
		boundaries[boundary.Date] = boundary
	}
	return boundaries, rows.Err()
}

func accountFoodDayRule(fallback FoodDayBoundaryRule, boundary FoodDayBoundary) FoodDayBoundaryRule {
	if boundary.StartsAt != nil {
		fallback.Sleep = &FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: *boundary.StartsAt}
	}
	return fallback
}

func validateFoodDayNeighbors(day time.Time, fallback FoodDayBoundaryRule, boundaries map[string]FoodDayBoundary) error {
	current := boundaries[day.Format(time.DateOnly)]
	previousDay := day.AddDate(0, 0, -1)
	if previousDay.Year() > 0 {
		previous := boundaries[previousDay.Format(time.DateOnly)]
		if err := validateFoodDayPair(previousDay, day, fallback, previous, current); err != nil {
			return err
		}
	}
	nextDay := day.AddDate(0, 0, 1)
	return validateFoodDayPair(day, nextDay, fallback, current, boundaries[nextDay.Format(time.DateOnly)])
}

func validateFoodDayPair(startDate, endDate time.Time, fallback FoodDayBoundaryRule, start, end FoodDayBoundary) error {
	latestStart, _, err := resolveFoodDayBoundary(startDate, fallback)
	if err != nil {
		return err
	}
	earliestEnd, _, err := resolveFoodDayBoundary(endDate, fallback)
	if err != nil {
		return err
	}
	// Either confirmed night can be removed independently. Every confirmed or
	// fallback start must therefore be earlier than every such end.
	if start.StartsAt != nil && start.StartsAt.After(latestStart) {
		latestStart = *start.StartsAt
	}
	if end.StartsAt != nil && end.StartsAt.Before(earliestEnd) {
		earliestEnd = *end.StartsAt
	}
	if !latestStart.Before(earliestEnd) {
		return ErrFoodDayBoundaryOrder
	}
	return nil
}

func (s *Store) AccountFoodDaySummary(ctx context.Context, account, date string) (Summary, error) {
	day, err := parseFoodDayDate(date)
	if err != nil {
		return Summary{}, err
	}
	next := day.AddDate(0, 0, 1)
	var summary Summary
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		fallback, err := accountFoodDayFallback(ctx, tx, account)
		if err != nil {
			return err
		}
		boundaries, err := foodDayBoundaries(ctx, tx, account, day, next)
		if err != nil {
			return err
		}
		_, summary, err = summarizeFoodDay(ctx, tx, account, date,
			accountFoodDayRule(fallback, boundaries[date]), accountFoodDayRule(fallback, boundaries[next.Format(time.DateOnly)]))
		return err
	})
	return summary, err
}
