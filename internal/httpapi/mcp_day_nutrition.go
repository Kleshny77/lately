package httpapi

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/nutrition"
)

const foodDayAfterWriteDescription = " With meal read access, a separate result block includes the current calorie, protein, fat and carbohydrate totals for the affected food day, computed after the write. " +
	"Use that food day directly. Do not substitute calendar totals unless requested. Show incomplete coverage briefly and name the period fallback when applicable. If totals are unavailable, the write receipt still applies."

type mcpFoodDayAfterWrite struct {
	FoodDays    []nutrition.FoodDayNutrition `json:"food_days"`
	Unavailable bool                         `json:"nutrition_unavailable,omitempty"`
}

// Keep the original write receipt in structuredContent and its JSON text fallback.
// The additional block is a current read, which can change on an idempotent retry.
func foodDayAfterWrite[T any](ctx context.Context, store *nutrition.Store, account string, canRead bool, receipt T, meals ...nutrition.Meal) *mcp.CallToolResult {
	if !canRead || len(meals) == 0 {
		return nil
	}
	mealIDs := make([]string, len(meals))
	for i, meal := range meals {
		mealIDs[i] = meal.ID
	}
	days, err := store.ReadMealsFoodDayNutrition(ctx, account, mealIDs)
	totals := mcpFoodDayAfterWrite{FoodDays: days}
	if err != nil {
		totals.FoodDays, totals.Unavailable = []nutrition.FoodDayNutrition{}, true
	}
	original, err := json.Marshal(receipt)
	if err != nil {
		return nil // Let the MCP SDK handle receipt serialization.
	}
	extra, err := json.Marshal(totals)
	if err != nil {
		extra = []byte(`{"food_days":[],"nutrition_unavailable":true}`)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: string(original)},
		&mcp.TextContent{Text: string(extra)},
	}}
}
