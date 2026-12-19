package httpapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const (
	listMealsForDateTool = "list_meals_for_date"
	repeatMealTool       = "repeat_meal"
)

type listMealsForDateInput struct {
	Date string `json:"date" jsonschema:"Explicit calendar date in YYYY-MM-DD. Resolve relative dates using the user's calendar context."`
}

type repeatMealInput struct {
	SourceMealID   string `json:"source_meal_id" jsonschema:"UUID of the selected weighed source meal."`
	SourceRevision int64  `json:"source_revision" jsonschema:"Revision of the source meal shown to the user."`
	Date           string `json:"date" jsonschema:"Confirmed calendar date for the new entry in YYYY-MM-DD."`
	Grams          *int   `json:"grams,omitempty" jsonschema:"Optional confirmed replacement weight in grams from 1 through 100000."`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"Key for this specific confirmed repeat. Keep it unchanged with the other arguments when retrying."`
}

func registerListMealsForDateTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: listMealsForDateTool,
		Description: "Preview up to 20 active weighed meal entries for one calendar date. " +
			"The list is ordered by entry timestamp and ID. Use consumed_at for actual consumption time when present. " +
			"Ask the user which entry to repeat when the selection is ambiguous. A truncated result contains only part of the candidates. " +
			"An empty result means there are no repeatable weighed candidates for this date.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input listMealsForDateInput) (*mcp.CallToolResult, nutrition.RepeatMealCandidates, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.RepeatMealCandidates{}, mcpToolError(apiError{Code: "storage_error"})
		}
		candidates, err := store.ListMealsForDate(ctx, account, input.Date)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.RepeatMealCandidates{}, mcpToolError(response)
		}
		return nil, candidates, nil
	})
}

func registerRepeatMealTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: repeatMealTool,
		Description: "Create a new meal after the user confirms the selected weighed source, target date and portion. " +
			"Omit grams to use the source weight. Use the source revision shown to the user. " +
			"Keep the original meal and its stock records intact. Handle any new stock debit separately with a confirmed lot. " +
			"After an interruption or an unconfirmed result, retry only on the same verified Lately account with the same source, revision, date, grams and idempotency key. " +
			"Refresh the selection after a revision conflict." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ repeatMealInput) (*mcp.CallToolResult, nutrition.Meal, error) {
		// The SDK's float64 normalization can round a revision used for compare-and-set.
		var input repeatMealInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, nutrition.Meal{}, mcpInvalidField(typeError.Field)
			}
			return nil, nutrition.Meal{}, mcpInvalidField("")
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, nutrition.Meal{}, mcpInvalidField("idempotency_key")
		}
		if input.SourceRevision < 1 || input.SourceRevision > maxMCPSafeInteger {
			return nil, nutrition.Meal{}, mcpInvalidField("source_revision")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		meal, err := store.RepeatMeal(ctx, account, input.IdempotencyKey, input.SourceMealID, nutrition.RepeatMeal{
			SourceRevision: input.SourceRevision, Date: input.Date, Grams: input.Grams,
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.Meal{}, mcpToolError(response)
		}
		return foodDayAfterWrite(ctx, store, account, true, meal, meal), meal, nil
	})
}
