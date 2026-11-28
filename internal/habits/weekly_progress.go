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
	days, err := s.ProgressRange(ctx, account, habitID, firstDay, lastDay)
	if err != nil {
		return nil, err
	}
	var weeks []WeekProgress
	for _, day := range days {
		date, err := time.Parse(time.DateOnly, day.Day)
		if err != nil {
			return nil, err
		}
		daysSinceMonday := (int(date.Weekday()-time.Monday) + 7) % 7
		if len(weeks) == 0 || daysSinceMonday == 0 {
			monday := date.AddDate(0, 0, -daysSinceMonday).Format(time.DateOnly)
			weeks = append(weeks, WeekProgress{WeekStart: monday, FirstDay: day.Day})
		}
		week := &weeks[len(weeks)-1]
		week.LastDay = day.Day
		week.CompletedCount += day.CompletedCount
		if day.Goal == nil {
			continue
		}
		// Even a few valid daily goals may sum beyond the range of int64.
		if week.GoalTotal == nil {
			week.GoalTotal = new(big.Int)
		}
		goal := int64(*day.Goal)
		week.GoalTotal.Add(week.GoalTotal, big.NewInt(goal))
		week.DaysWithGoal++
		if day.CompletedCount >= goal {
			week.DaysMeetingGoal++
		}
	}
	return weeks, nil
}
