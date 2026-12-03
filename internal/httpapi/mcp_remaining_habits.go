package httpapi

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/habits"
)

const remainingHabitsTool = "get_remaining_habits"

type remainingHabitsInput struct {
	Date  string  `json:"date" jsonschema:"Explicit calendar date in YYYY-MM-DD. Resolve today from the user's local calendar context."`
	After *string `json:"after,omitempty" jsonschema:"Continuation cursor from next_after on the preceding page for the same date."`
	Limit *int    `json:"limit,omitempty" jsonschema:"Page size from 1 to 100. Defaults to 20."`
}

func registerRemainingHabitsTool(server *mcp.Server, store *habits.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: remainingHabitsTool,
		Description: "Read unfinished habit goals and incomplete compound habit parts for one calendar date. " +
			"Use the user's local calendar to resolve relative dates. Habits with no goal for that date are omitted. " +
			"An empty first page means there are no unfinished configured goals on that date. Follow next_after to continue beyond the current page.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input remainingHabitsInput) (*mcp.CallToolResult, habits.RemainingHabitPage, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, habits.RemainingHabitPage{}, mcpToolError(apiError{Code: "storage_error"})
		}
		limit := 20
		if input.Limit != nil {
			limit = *input.Limit
		}
		page, err := store.RemainingForDay(ctx, account, input.Date, input.After, limit)
		switch {
		case errors.Is(err, habits.ErrInvalidDay):
			return nil, habits.RemainingHabitPage{}, mcpInvalidField("date")
		case errors.Is(err, habits.ErrInvalidHabitID):
			return nil, habits.RemainingHabitPage{}, mcpInvalidField("after")
		case errors.Is(err, habits.ErrInvalidHabitListLimit):
			return nil, habits.RemainingHabitPage{}, mcpInvalidField("limit")
		case err != nil:
			_, response := apiErrorResponse(err)
			return nil, habits.RemainingHabitPage{}, mcpToolError(response)
		}
		return nil, page, nil
	})
}
