package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const foodDayBodyLimitBytes = 1024

func (a api) getFoodDaySettings(w http.ResponseWriter, r *http.Request, account string) {
	settings, err := a.store.FoodDaySettings(r.Context(), account)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a api) saveFoodDaySettings(w http.ResponseWriter, r *http.Request, account string) {
	var body struct {
		TimeZone string          `json:"time_zone"`
		Bedtime  json.RawMessage `json:"bedtime"`
	}
	if !readJSON(w, r, &body, foodDayBodyLimitBytes) {
		return
	}
	settings := nutrition.FoodDaySettings{TimeZone: body.TimeZone}
	if err := json.Unmarshal(body.Bedtime, &settings.Bedtime); err != nil {
		invalid(w, "bedtime")
		return
	}
	if err := a.store.SaveFoodDaySettings(r.Context(), account, settings); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a api) getFoodDayBoundary(w http.ResponseWriter, r *http.Request, account string) {
	boundary, err := a.store.FoodDayBoundary(r.Context(), account, r.PathValue("date"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, boundary)
}

func (a api) saveFoodDayBoundary(w http.ResponseWriter, r *http.Request, account string) {
	var body struct {
		Revision *int64          `json:"revision"`
		StartsAt json.RawMessage `json:"starts_at"`
		TimeZone json.RawMessage `json:"time_zone"`
	}
	if !readJSON(w, r, &body, foodDayBodyLimitBytes) {
		return
	}
	if body.Revision == nil {
		invalid(w, "revision")
		return
	}
	input := nutrition.FoodDayBoundary{Date: r.PathValue("date"), Revision: *body.Revision}
	if err := json.Unmarshal(body.TimeZone, &input.TimeZone); err != nil {
		invalid(w, "time_zone")
		return
	}
	var startsAt *string
	if err := json.Unmarshal(body.StartsAt, &startsAt); err != nil {
		invalid(w, "starts_at")
		return
	}
	if startsAt != nil {
		at, err := time.Parse(time.RFC3339Nano, *startsAt)
		if err != nil || !consumedAtPattern.MatchString(*startsAt) {
			invalid(w, "starts_at")
			return
		}
		input.StartsAt = &at
	}
	boundary, err := a.store.SaveFoodDayBoundary(r.Context(), account, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, boundary)
}

func (a api) getFoodDaySummary(w http.ResponseWriter, r *http.Request, account string) {
	summary, err := a.store.AccountFoodDaySummary(r.Context(), account, r.PathValue("date"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

const foodDaySummaryToolName = "get_food_day_summary"

type getFoodDaySummaryInput struct {
	Date string `json:"date" jsonschema:"Food day label as YYYY-MM-DD. Use the date requested by the owner."`
}

func registerFoodDaySummaryTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        foodDaySummaryToolName,
		Description: "Read the owner's nutrition totals by food day. The food day follows the owner's sleep schedule. Meals with only a calendar date are excluded.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getFoodDaySummaryInput) (*mcp.CallToolResult, nutrition.Summary, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.Summary{}, mcpToolError(apiError{Code: "storage_error"})
		}
		summary, err := store.AccountFoodDaySummary(ctx, account, input.Date)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.Summary{}, mcpToolError(response)
		}
		return nil, summary, nil
	})
}
