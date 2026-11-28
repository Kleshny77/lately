package habits

import (
	"context"
	"math/big"
	"time"
)

type WeekProgress struct {
	WeekStart       string
	FirstDay        string
	LastDay         string
	CompletedCount  int64
	GoalTotal       *big.Int
	DaysWithGoal    int
	DaysMeetingGoal int
}

// WeeklyProgress groups one daily snapshot by Monday. Only requested days contribute.
func (s *Store) WeeklyProgress(ctx context.Context, account, habitID, firstDay, lastDay string) ([]WeekProgress, error) {
	periods, err := s.progressByPeriod(ctx, account, habitID, firstDay, lastDay, func(date time.Time) time.Time {
		daysSinceMonday := (int(date.Weekday()-time.Monday) + 7) % 7
		return date.AddDate(0, 0, -daysSinceMonday)
	})
	if err != nil {
		return nil, err
	}
	weeks := make([]WeekProgress, len(periods))
	for i, period := range periods {
		weeks[i] = WeekProgress{
			WeekStart:       period.start.Format(time.DateOnly),
			FirstDay:        period.firstDay,
			LastDay:         period.lastDay,
			CompletedCount:  period.completedCount,
			GoalTotal:       period.goalTotal,
			DaysWithGoal:    period.daysWithGoal,
			DaysMeetingGoal: period.daysMeetingGoal,
		}
	}
	return weeks, nil
}
