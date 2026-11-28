package habits

import (
	"context"
	"math/big"
	"time"
)

type MonthProgress struct {
	MonthStart      string
	FirstDay        string
	LastDay         string
	CompletedCount  int64
	GoalTotal       *big.Int
	DaysWithGoal    int
	DaysMeetingGoal int
}

// MonthlyProgress groups one daily snapshot by calendar month. Only requested days contribute.
func (s *Store) MonthlyProgress(ctx context.Context, account, habitID, firstDay, lastDay string) ([]MonthProgress, error) {
	periods, err := s.progressByPeriod(ctx, account, habitID, firstDay, lastDay, func(date time.Time) time.Time {
		return date.AddDate(0, 0, 1-date.Day())
	})
	if err != nil {
		return nil, err
	}
	months := make([]MonthProgress, len(periods))
	for i, period := range periods {
		months[i] = MonthProgress{
			MonthStart:      period.start.Format(time.DateOnly),
			FirstDay:        period.firstDay,
			LastDay:         period.lastDay,
			CompletedCount:  period.completedCount,
			GoalTotal:       period.goalTotal,
			DaysWithGoal:    period.daysWithGoal,
			DaysMeetingGoal: period.daysMeetingGoal,
		}
	}
	return months, nil
}
