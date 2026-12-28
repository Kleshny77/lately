package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const correctMealTimeTool = "correct_meal_time"

type mealTimeCorrectionBody struct {
	Revision   int64  `json:"revision" jsonschema:"Current meal revision."`
	ConsumedAt string `json:"consumed_at" jsonschema:"Confirmed exact time of eating in RFC 3339 with explicit offset or Z. Its local date becomes the stored calendar date."`
}

type correctMealTimeInput struct {
	mealTimeCorrectionBody
	MealID         string `json:"meal_id" jsonschema:"UUID of the existing meal to correct."`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"Reuse this key only to retry the exact original correction under the same account."`
}

func parseMealTimeCorrection(body mealTimeCorrectionBody) (nutrition.CorrectMealTime, string) {
	if body.Revision < 1 || body.Revision >= maxMCPSafeInteger {
		return nutrition.CorrectMealTime{}, "revision"
	}
	consumedAt, valid := parseMealConsumedAt(&body.ConsumedAt)
	if !valid {
		return nutrition.CorrectMealTime{}, "consumed_at"
	}
	if _, err := nutrition.NormalizeMealConsumedAt(consumedAt); err != nil {
		return nutrition.CorrectMealTime{}, "consumed_at"
	}
	// The store needs the original offset to determine the local calendar date.
	return nutrition.CorrectMealTime{Revision: body.Revision, ConsumedAt: *consumedAt}, ""
}

func (a api) correctMealTime(w http.ResponseWriter, r *http.Request, account string) {
	id, ok := readMealID(w, r)
	if !ok {
		return
	}
	var body mealTimeCorrectionBody
	operation, ok := readCommand(w, r, &body)
	if !ok {
		return
	}
	input, field := parseMealTimeCorrection(body)
	if field != "" {
		invalid(w, field)
		return
	}
	recorded, err := a.store.CorrectMealTime(r.Context(), account, operation, id, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, componentStockMealResult(recorded))
}

func registerMealTimeCorrectionTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	mcp.AddTool(server, &mcp.Tool{
		Name: correctMealTimeTool,
		Description: "Correct the confirmed exact time of an existing meal without creating a new meal. " +
			"The supplied UTC offset determines its stored calendar date. The correction may affect ingredient stock debits. " +
			"Review each returned stock outcome; pending requires a separate confirmation. " +
			"Resolve a revision conflict before submitting a new correction and retry only with identical arguments and key on the same account. " +
			"If the meal changes food days, use get_food_day to refresh both days." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ correctMealTimeInput) (*mcp.CallToolResult, mcpComponentStockMealResult, error) {
		var body correctMealTimeInput
		if err := json.Unmarshal(req.Params.Arguments, &body); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, mcpComponentStockMealResult{}, mcpInvalidField(typeError.Field)
			}
			return nil, mcpComponentStockMealResult{}, mcpInvalidField("")
		}
		id, valid := normalizeUUID(body.MealID)
		if !valid {
			return nil, mcpComponentStockMealResult{}, mcpToolError(apiError{Code: "meal_not_found"})
		}
		if !operationPattern.MatchString(body.IdempotencyKey) {
			return nil, mcpComponentStockMealResult{}, mcpInvalidField("idempotency_key")
		}
		input, field := parseMealTimeCorrection(body.mealTimeCorrectionBody)
		if field != "" {
			return nil, mcpComponentStockMealResult{}, mcpInvalidField(field)
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, mcpComponentStockMealResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		recorded, err := store.CorrectMealTime(ctx, account, body.IdempotencyKey, id, input)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, mcpComponentStockMealResult{}, mcpToolError(response)
		}
		result := componentStockMealResult(recorded)
		return foodDayAfterWrite(ctx, store, account, canRead, result, recorded.Meal), result, nil
	})
}
