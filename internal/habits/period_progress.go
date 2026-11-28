package habits

import (
	"context"
	"math/big"
	"time"
)

type periodProgress struct {
	start           time.Time
	firstDay        string
	lastDay         string
	completedCount  int64
	goalTotal       *big.Int
	daysWithGoal    int
	daysMeetingGoal int
}

func (s *Store) progressByPeriod(ctx context.Context, account, habitID, firstDay, lastDay string, startOfPeriod func(time.Time) time.Time) ([]periodProgress, error) {
	days, err := s.ProgressRange(ctx, account, habitID, firstDay, lastDay)
	if err != nil {
		return nil, err
	}
	var periods []periodProgress
	for _, day := range days {
		date, err := time.Parse(time.DateOnly, day.Day)
		if err != nil {
			return nil, err
		}
		start := startOfPeriod(date)
		if len(periods) == 0 || !start.Equal(periods[len(periods)-1].start) {
			periods = append(periods, periodProgress{start: start, firstDay: day.Day})
		}
		period := &periods[len(periods)-1]
		period.lastDay = day.Day
		period.completedCount += day.CompletedCount
		if day.Goal == nil {
			continue
		}
		// Even a few valid daily goals may sum beyond the range of int64.
		if period.goalTotal == nil {
			period.goalTotal = new(big.Int)
		}
		goal := int64(*day.Goal)
		period.goalTotal.Add(period.goalTotal, big.NewInt(goal))
		period.daysWithGoal++
		if day.CompletedCount >= goal {
			period.daysMeetingGoal++
		}
	}
	return periods, nil
}
