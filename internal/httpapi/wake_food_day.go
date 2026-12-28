package httpapi

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const (
	wakeFoodDayOverviewPath = "/v1/nutrition/food-days/{date}/overview"
	wakeFoodDayToolName     = "get_food_day"
)

func (a api) getWakeFoodDayOverview(w http.ResponseWriter, r *http.Request, account string) {
	date := r.PathValue("date")
	if !validDate(date) {
		invalid(w, "date")
		return
	}
	if !readEmptyBody(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		invalid(w, "query")
		return
	}
	result, err := a.store.ReadWakeFoodDay(r.Context(), account, date)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type wakeFoodDayInput struct {
	Date string `json:"date" jsonschema:"Explicit food day label in YYYY-MM-DD. Use the date requested by the user."`
}

type mcpWakeFoodDayOverview struct {
	nutrition.WakeFoodDayOverview
	Nutrition nutrition.FoodDayNutrition `json:"nutrition"`
}

func registerWakeFoodDayTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: wakeFoodDayToolName,
		Description: "Read a food day’s active meals and calorie, protein, fat and carbohydrate totals from one snapshot. " +
			"Use this for the food day based on confirmed main sleep and wakes, or the account’s fallback boundary. " +
			"State the fallback briefly when basis is configured_bedtime (preferences.bedtime) or default_boundary (03:00 in preferences.time_zone). " +
			"If preferences.time_zone is null and a timed meal uses its recorded date, explain that the user can set their time zone in food day settings. " +
			"Use nutrition.period to identify the period. For a mixed day, use nutrition.period_bases to report the fallback. Use missing entries to explain partial totals. " +
			"Null amounts mean unknown. A known zero counts as data. Use list_meals_for_date for calendar-date repeat candidates.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input wakeFoodDayInput) (*mcp.CallToolResult, mcpWakeFoodDayOverview, error) {
		if !validDate(input.Date) {
			return nil, mcpWakeFoodDayOverview{}, mcpInvalidField("date")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, mcpWakeFoodDayOverview{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, coverage, err := store.ReadWakeFoodDayWithNutrition(ctx, account, input.Date)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, mcpWakeFoodDayOverview{}, mcpToolError(response)
		}
		return nil, mcpWakeFoodDayOverview{WakeFoodDayOverview: result, Nutrition: coverage}, nil
	})
}
