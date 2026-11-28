package httpapi

import (
	"errors"
	"math/big"
	"net/http"
	"strconv"

	"lately/internal/habits"
)

type habitHistory struct {
	GroupBy string               `json:"group_by"`
	Periods []habitHistoryPeriod `json:"periods"`
}

type habitHistoryPeriod struct {
	PeriodStart     string  `json:"period_start"`
	FirstDay        string  `json:"first_day"`
	LastDay         string  `json:"last_day"`
	CompletedCount  int64   `json:"completed_count"`
	GoalTotal       *string `json:"goal_total"`
	DaysWithGoal    int     `json:"days_with_goal"`
	DaysMeetingGoal int     `json:"days_meeting_goal"`
}

func (a api) getHabitHistory(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := normalizeUUID(r.PathValue("id"))
	if !ok {
		writeError(w, habits.ErrNotFound)
		return
	}
	query, ok := readQuery(w, r)
	if !ok {
		return
	}
	from, to := query["from"], query["to"]
	if len(from) != 1 || len(to) != 1 {
		invalid(w, "range")
		return
	}
	groupBy := query["group_by"]
	if len(groupBy) != 1 {
		invalid(w, "group_by")
		return
	}

	ctx := r.Context()
	response := habitHistory{GroupBy: groupBy[0]}
	var err error
	switch response.GroupBy {
	case "day":
		var days []habits.DatedProgress
		days, err = a.habitStore.ProgressRange(ctx, account, id, from[0], to[0])
		response.Periods = make([]habitHistoryPeriod, len(days))
		for i, day := range days {
			period := habitHistoryPeriod{
				PeriodStart: day.Day, FirstDay: day.Day, LastDay: day.Day, CompletedCount: day.CompletedCount,
			}
			if day.Goal != nil {
				period.GoalTotal = new(strconv.Itoa(*day.Goal))
				period.DaysWithGoal = 1
				if day.CompletedCount >= int64(*day.Goal) {
					period.DaysMeetingGoal = 1
				}
			}
			response.Periods[i] = period
		}
	case "week":
		var weeks []habits.WeekProgress
		weeks, err = a.habitStore.WeeklyProgress(ctx, account, id, from[0], to[0])
		response.Periods = make([]habitHistoryPeriod, len(weeks))
		for i, week := range weeks {
			response.Periods[i] = habitHistoryPeriod{
				PeriodStart: week.WeekStart, FirstDay: week.FirstDay, LastDay: week.LastDay,
				CompletedCount: week.CompletedCount, GoalTotal: historyGoalTotal(week.GoalTotal),
				DaysWithGoal: week.DaysWithGoal, DaysMeetingGoal: week.DaysMeetingGoal,
			}
		}
	case "month":
		var months []habits.MonthProgress
		months, err = a.habitStore.MonthlyProgress(ctx, account, id, from[0], to[0])
		response.Periods = make([]habitHistoryPeriod, len(months))
		for i, month := range months {
			response.Periods[i] = habitHistoryPeriod{
				PeriodStart: month.MonthStart, FirstDay: month.FirstDay, LastDay: month.LastDay,
				CompletedCount: month.CompletedCount, GoalTotal: historyGoalTotal(month.GoalTotal),
				DaysWithGoal: month.DaysWithGoal, DaysMeetingGoal: month.DaysMeetingGoal,
			}
		}
	default:
		invalid(w, "group_by")
		return
	}
	switch {
	case errors.Is(err, habits.ErrInvalidDay), errors.Is(err, habits.ErrInvalidRange):
		invalid(w, "range")
	case err != nil:
		writeError(w, err)
	default:
		writeJSON(w, http.StatusOK, response)
	}
}

func historyGoalTotal(goal *big.Int) *string {
	if goal == nil {
		return nil
	}
	return new(goal.String())
}
