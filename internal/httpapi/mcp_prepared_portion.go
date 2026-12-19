package httpapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const mcpWholeBatchBasis = "whole"

type correctPreparedMealPortionInput struct {
	MealID         string                          `json:"meal_id" jsonschema:"UUID of the existing meal linked to a prepared batch"`
	Revision       int64                           `json:"revision" jsonschema:"Current revision of the meal"`
	Basis          string                          `json:"basis,omitempty" jsonschema:"The confirmed fraction is of the whole prepared batch"`
	Fraction       nutrition.PreparedBatchFraction `json:"fraction,omitempty" jsonschema:"New fraction of the whole batch, with 1 <= numerator <= denominator"`
	Grams          *int                            `json:"grams,omitempty" jsonschema:"Confirmed eaten grams when the finished batch yield is known"`
	IdempotencyKey string                          `json:"idempotency_key" jsonschema:"Key for this correction. Reuse it to retry the same correction through MCP or REST."`
}

func registerPreparedMealPortionTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	schema, err := jsonschema.For[correctPreparedMealPortionInput](nil)
	if err != nil {
		panic(err)
	}
	properties := schema.Properties
	properties["revision"].Minimum = new(float64(1))
	properties["revision"].Maximum = new(float64(maxMCPSafeInteger - 1))
	properties["basis"].Enum = []any{mcpWholeBatchBasis}
	properties["grams"].Type, properties["grams"].Types = "integer", nil
	properties["grams"].Minimum = new(float64(1))
	properties["grams"].Maximum = new(float64(100000))
	properties["idempotency_key"].Pattern = operationPattern.String()
	schema.OneOf = []*jsonschema.Schema{
		{
			Required: []string{"basis", "fraction"},
			Not:      &jsonschema.Schema{Required: []string{"grams"}},
		},
		{
			Required: []string{"grams"},
			Not: &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
				{Required: []string{"basis"}},
				{Required: []string{"fraction"}},
			}},
		},
	}
	for _, name := range []string{"numerator", "denominator"} {
		part := properties["fraction"].Properties[name]
		part.Minimum = new(float64(1))
		part.Maximum = new(float64(maxMCPSafeInteger))
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "correct_prepared_meal_portion",
		InputSchema: schema,
		Description: "Correct an existing meal linked to a prepared batch by its known ID and current revision. " +
			"Use confirmed eaten grams with a known finished batch yield, or an explicitly confirmed fraction of the original whole batch. " +
			"Clarify unclear quantities, fractions of the remaining batch, or household measures before recording. " +
			"Reuse the same idempotency key to retry the same correction through MCP or REST. Resolve a revision conflict before sending a new correction." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ correctPreparedMealPortionInput) (*mcp.CallToolResult, nutrition.Meal, error) {
		// Read exact integers before the SDK's float64 normalization can round them.
		var input correctPreparedMealPortionInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, nutrition.Meal{}, mcpInvalidField(typeError.Field)
			}
			return nil, nutrition.Meal{}, mcpInvalidField("")
		}
		id, valid := normalizeUUID(input.MealID)
		if !valid {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "meal_not_found"})
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, nutrition.Meal{}, mcpInvalidField("idempotency_key")
		}
		if input.Grams == nil && input.Basis != mcpWholeBatchBasis {
			return nil, nutrition.Meal{}, mcpInvalidField("basis")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		meal, err := store.CorrectPreparedPortion(ctx, account, input.IdempotencyKey, id, nutrition.CorrectPreparedPortion{
			Revision: input.Revision, Basis: input.Basis, Fraction: input.Fraction, Grams: input.Grams,
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.Meal{}, mcpToolError(response)
		}
		return foodDayAfterWrite(ctx, store, account, canRead, meal, meal), meal, nil
	})
}
