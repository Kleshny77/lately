package httpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const dailyProteinChangeTool = "explain_daily_protein_change"

type dailyProteinChangeInput struct {
	Date string `json:"date" jsonschema:"Exact calendar date of the summary, YYYY-MM-DD. For example, 2026-12-03."`
}

type linkedMealProteinChange struct {
	nutrition.MealProteinChange
	MealWebPath string `json:"meal_web_path"`
	MealURL     string `json:"meal_url,omitempty"`
}

type dailyProteinChangeResult struct {
	CurrentSummary nutrition.Summary        `json:"current_summary"`
	LatestChange   *linkedMealProteinChange `json:"latest_change,omitempty"`
}

func registerDailyProteinChangeTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, webOrigin string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: dailyProteinChangeTool,
		Description: "Explain the latest change to one meal's protein contribution after its product or composition changed. " +
			"Use the exact calendar date. The latest change describes one saved transition. The current summary includes all committed meals of the selected date and may reflect unrelated edits. " +
			"When no matching saved product or composition transition is found, the result contains only the current summary. Reasons are changes in saved data. When portions also changed, the difference includes their effect. " +
			"Compare displayed lower and upper differences separately and preserve any estimate or unknown status. If either contribution is unknown, the difference is absent. " +
			"Use meal_url to link the authenticated meal screen when present, or use meal_id with get_meal.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input dailyProteinChangeInput) (*mcp.CallToolResult, dailyProteinChangeResult, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, dailyProteinChangeResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		report, err := store.ExplainDailyProteinChange(ctx, account, input.Date)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, dailyProteinChangeResult{}, mcpToolError(response)
		}
		result := dailyProteinChangeResult{CurrentSummary: report.CurrentSummary}
		if report.LatestChange != nil {
			path := "/#meal=" + report.LatestChange.MealID
			result.LatestChange = &linkedMealProteinChange{MealProteinChange: *report.LatestChange, MealWebPath: path}
			if webOrigin != "" {
				result.LatestChange.MealURL = webOrigin + path
			}
		}
		return nil, result, nil
	})
}
