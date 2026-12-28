package httpapi

import (
	"context"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/nutrition"
)

const (
	recordPieceMealTool = "record_piece_meal"
	maxPieceMealPieces  = 100000
)

type recordPieceMealInput struct {
	IdempotencyKey string  `json:"idempotency_key" jsonschema:"Stable key for this meal. Reuse it only with the same arguments on the same account."`
	Name           string  `json:"name" jsonschema:"Confirmed food name."`
	Date           string  `json:"date" jsonschema:"Confirmed date written YYYY-MM-DD."`
	Pieces         string  `json:"pieces" jsonschema:"Confirmed positive whole number of pieces actually eaten, as a decimal string."`
	SourceText     string  `json:"source_text" jsonschema:"Original wording describing the reported portion."`
	ProductID      *string `json:"product_id,omitempty" jsonschema:"Existing card UUID, when the product is known."`
}

func registerPieceMealTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	schema, err := jsonschema.For[recordPieceMealInput](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["idempotency_key"].Pattern = operationPattern.String()
	schema.Properties["pieces"].Pattern = `^[1-9][0-9]{0,5}$`
	mcp.AddTool(server, &mcp.Tool{
		Name:        recordPieceMealTool,
		InputSchema: schema,
		Description: "Record a confirmed whole-number portion with an unknown weight in the food diary. " +
			"Use when the owner knows the number eaten but the mass per piece is unknown. The meal keeps the number and original wording, with unknown mass. " +
			"Do not infer a weight from the package or use this tool when the number eaten is unknown. This records diary evidence only and does not change stock. " +
			"Use a separate confirmed stock action to close a particular finished package." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input recordPieceMealInput) (*mcp.CallToolResult, nutrition.Meal, error) {
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, nutrition.Meal{}, mcpInvalidField("idempotency_key")
		}
		pieces, err := strconv.ParseUint(input.Pieces, 10, 32)
		if err != nil || pieces < 1 || pieces > maxPieceMealPieces || strconv.FormatUint(pieces, 10) != input.Pieces {
			return nil, nutrition.Meal{}, mcpInvalidField("pieces")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		amountMilli := int64(pieces) * 1000
		result, err := store.CreateHouseholdMeal(ctx, account, input.IdempotencyKey, nutrition.CreateHouseholdMeal{
			Name: input.Name, Date: input.Date, ProductID: input.ProductID,
			HouseholdPortion: &nutrition.HouseholdPortionInput{
				Unit: "piece", QuantityMinMilli: amountMilli, QuantityMaxMilli: amountMilli, SourceText: input.SourceText,
			},
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.Meal{}, mcpToolError(response)
		}
		return foodDayAfterWrite(ctx, store, account, canRead, result, result), result, nil
	})
}
