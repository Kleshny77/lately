package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

type mcpRefinedStockDebit struct {
	mcpStockDebit
	ConsumedAt      *time.Time `json:"consumed_at,omitempty" jsonschema:"Physical time of eating in RFC 3339, only when confirmed by the owner. Do not copy the time the meal was entered."`
	CountID         *string    `json:"count_id,omitempty" jsonschema:"ID of the manual count that the owner is referring to. Use with position instead of consumed_at."`
	Position        string     `json:"position,omitempty" jsonschema:"Confirmed before or after the named manual count. Omit if the owner does not know."`
	ReplaceExisting bool       `json:"replace_existing,omitempty" jsonschema:"True only when the owner confirms this lot should replace the meal's already completed debit."`
}

type refineStockMealInput struct {
	MealID         string                `json:"meal_id" jsonschema:"ID of the original meal."`
	Revision       int64                 `json:"revision" jsonschema:"Current revision of the original meal."`
	ProductID      string                `json:"product_id" jsonschema:"ID of the confirmed product card."`
	Grams          *int                  `json:"grams,omitempty" jsonschema:"Confirmed corrected eaten mass. Omit to keep the current grams."`
	IdempotencyKey string                `json:"idempotency_key" jsonschema:"Reuse with the same arguments after a missing response."`
	StockDebit     *mcpRefinedStockDebit `json:"stock_debit,omitempty" jsonschema:"Include only when the physical lot and quantity are confirmed separately."`
}

type refinedStockMeal struct {
	Meal              nutrition.Meal               `json:"meal"`
	StockDebit        mcpStockDebitState           `json:"stock_debit"`
	TimeCount         *nutrition.CurrentStockCount `json:"time_count,omitempty"`
	RequiresExactTime bool                         `json:"requires_exact_time,omitempty"`
}

func registerRefineStockMealTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	schema, err := jsonschema.For[refineStockMealInput](nil)
	if err != nil {
		panic(err)
	}
	fields := schema.Properties
	fields["revision"].Minimum, fields["revision"].Maximum = new(float64(1)), new(float64(maxMCPSafeInteger-1))
	fields["grams"].Minimum, fields["grams"].Maximum = new(float64(1)), new(float64(100000))
	fields["idempotency_key"].Pattern = operationPattern.String()
	debit := fields["stock_debit"]
	debit.Type, debit.Types = "object", nil
	setMCPStockDebitSchema(debit.Properties)
	debit.Properties["position"].Enum = []any{"before", "after"}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "refine_stock_meal",
		InputSchema: schema,
		Description: "Correct the product or eaten grams of an already saved meal. Reuse its ID; keep its original calendar date and entry time. " +
			"Record a stock debit only for an explicitly verified lot and physical quantity. Eligible direct gram-for-gram debits on active lots follow corrected grams; other explicit debits retain their quantities. Ordinary debits do not need a manual count. " +
			"Use stock_debit.replace_existing only when the owner confirms replacing a completed debit with a different lot. " +
			"A replacement that returns stock_timing_confirmation_required has not changed either lot or the meal. Ask about the returned time_count before retrying. " +
			"If pending with timing_unknown, use time_count to clarify whether the meal was eaten before or after that manual count. " +
			"When requires_exact_time is true, the count cannot be assigned to this lot by label and unit. Only use a known physical timestamp to confirm the debit in that case. " +
			"Use a confirmed physical timestamp or the confirmed relation to the specific count, never an invented time or the meal's entry time. " +
			"A confirmed date alone establishes the relation only when the entire day in the owner's known timezone lies on one side of the count. " +
			"If the owner cannot establish the order, keep the pending debit. Reuse identical arguments and key to retry. Use a fresh key and the returned meal revision when adding new evidence." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ refineStockMealInput) (*mcp.CallToolResult, refinedStockMeal, error) {
		// Read integer fields before the SDK converts JSON numbers to float64.
		var input refineStockMealInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, refinedStockMeal{}, mcpInvalidField(typeError.Field)
			}
			return nil, refinedStockMeal{}, mcpInvalidField("")
		}
		mealID, valid := normalizeUUID(input.MealID)
		if !valid {
			return nil, refinedStockMeal{}, mcpToolError(apiError{Code: "meal_not_found"})
		}
		command, err := refineStockMealCommand(input)
		if err != nil {
			return nil, refinedStockMeal{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, refinedStockMeal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, err := store.RefineStockMeal(ctx, account, input.IdempotencyKey, mealID, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, refinedStockMeal{}, mcpToolError(response)
		}
		reply := refinedStockMeal{
			Meal: result.Meal, StockDebit: stockDebitResult(result.StockDebit), RequiresExactTime: result.RequiresExactTime,
		}
		if result.TimeCount != nil {
			reply.TimeCount = new(nutrition.StockCountObservation(*result.TimeCount))
		}
		return foodDayAfterWrite(ctx, store, account, canRead, reply, result.Meal), reply, nil
	})
}

func refineStockMealCommand(input refineStockMealInput) (nutrition.RefineStockMeal, error) {
	productID, valid := normalizeUUID(input.ProductID)
	switch {
	case !valid:
		return nutrition.RefineStockMeal{}, mcpInvalidField("product_id")
	case !operationPattern.MatchString(input.IdempotencyKey):
		return nutrition.RefineStockMeal{}, mcpInvalidField("idempotency_key")
	case input.Revision < 1 || input.Revision >= maxMCPSafeInteger:
		return nutrition.RefineStockMeal{}, mcpInvalidField("revision")
	case input.Grams != nil && !validGrams(*input.Grams):
		return nutrition.RefineStockMeal{}, mcpInvalidField("grams")
	}
	command := nutrition.RefineStockMeal{Revision: input.Revision, ProductID: productID, Grams: input.Grams}
	if input.StockDebit == nil {
		return command, nil
	}
	debit, err := parseMCPStockDebit(input.StockDebit.mcpStockDebit, "stock_debit.")
	if err != nil {
		return nutrition.RefineStockMeal{}, err
	}
	command.StockDebit = &debit
	command.ReplaceExisting = input.StockDebit.ReplaceExisting
	command.ConsumedAt = input.StockDebit.ConsumedAt
	command.CountPosition = input.StockDebit.Position
	if input.StockDebit.CountID != nil {
		countID, valid := normalizeUUID(*input.StockDebit.CountID)
		if !valid {
			return nutrition.RefineStockMeal{}, mcpInvalidField("stock_debit.count_id")
		}
		command.CountID = &countID
	}
	return command, nil
}
