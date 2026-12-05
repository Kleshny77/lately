package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type InvalidFoodDayPreferences struct{ Field string }

func (e InvalidFoodDayPreferences) Error() string { return "invalid food day preference " + e.Field }

type FoodDayPreferences struct {
	TimeZone *string `json:"time_zone"`
	Bedtime  *string `json:"bedtime"`
}

func readFoodDayPreferences(ctx context.Context, db mealQueryer, account string) (FoodDayPreferences, error) {
	var preferences FoodDayPreferences
	err := db.QueryRow(ctx, `SELECT time_zone, bedtime FROM food_day_preferences WHERE account_id=$1`, account).
		Scan(&preferences.TimeZone, &preferences.Bedtime)
	if errors.Is(err, pgx.ErrNoRows) {
		return FoodDayPreferences{}, nil
	}
	return preferences, err
}

func (s *Store) GetFoodDayPreferences(ctx context.Context, account string) (FoodDayPreferences, error) {
	return readFoodDayPreferences(ctx, s.db, account)
}

func (s *Store) SetFoodDayPreferences(ctx context.Context, account string, preferences FoodDayPreferences) (FoodDayPreferences, error) {
	if preferences.TimeZone == nil {
		return FoodDayPreferences{}, InvalidFoodDayPreferences{Field: "time_zone"}
	}
	if _, err := preferences.fallbackRule(); err != nil {
		return FoodDayPreferences{}, err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO food_day_preferences (account_id, time_zone, bedtime) VALUES ($1, $2, $3)
		ON CONFLICT (account_id) DO UPDATE SET time_zone=EXCLUDED.time_zone, bedtime=EXCLUDED.bedtime`,
		account, preferences.TimeZone, preferences.Bedtime)
	if err != nil {
		return FoodDayPreferences{}, err
	}
	return preferences, nil
}

func (p FoodDayPreferences) fallbackRule() (*FoodDayBoundaryRule, error) {
	if p.TimeZone == nil {
		return nil, nil
	}
	zone, err := loadFoodDayLocation(*p.TimeZone)
	if err != nil {
		return nil, InvalidFoodDayPreferences{Field: "time_zone"}
	}
	rule := &FoodDayBoundaryRule{Location: zone}
	if p.Bedtime != nil {
		at, err := time.Parse("15:04", *p.Bedtime)
		if err != nil || at.Format("15:04") != *p.Bedtime {
			return nil, InvalidFoodDayPreferences{Field: "bedtime"}
		}
		rule.Bedtime = &FoodDayBedtime{Hour: at.Hour(), Minute: at.Minute()}
	}
	return rule, nil
}
