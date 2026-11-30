package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

type mcpStockDebit struct {
	LotID         string `json:"lot_id" jsonschema:"Explicitly identified lot UUID. Clarify the lot when more than one matches."`
	QuantityMilli string `json:"quantity_milli" jsonschema:"Confirmed physical quantity in thousandths of the lot unit, as a decimal string. One piece is 1000."`
	QuantityUnit  string `json:"quantity_unit" jsonschema:"Original physical unit of the lot."`
}

type recordStockMealInput struct {
	IdempotencyKey          string                     `json:"idempotency_key" jsonschema:"Reuse this key and the same command after an interrupted response or to retry through REST."`
	Name                    string                     `json:"name" jsonschema:"Confirmed meal name."`
	Date                    string                     `json:"date" jsonschema:"Confirmed calendar date of the meal, written YYYY-MM-DD."`
	Grams                   int                        `json:"grams" jsonschema:"Confirmed eaten mass in grams, independent of the physical stock quantity."`
	ProductID               *string                    `json:"product_id,omitempty" jsonschema:"Existing confirmed product card UUID, if known."`
	CompositionVersionID    *string                    `json:"composition_version_id,omitempty" jsonschema:"Known explicit composition version, if used instead of product_id or manual protein."`
	ProteinMgPer100g        *int                       `json:"protein_mg_per_100g,omitempty" jsonschema:"Known protein per 100 g in milligrams. Omit if unknown or when selecting a product or composition."`
	ProteinEstimate         *nutrition.ProteinEstimate `json:"protein_estimate,omitempty" jsonschema:"Optional explicitly sourced protein estimate for product_id."`
	StockDebit              *mcpStockDebit             `json:"stock_debit,omitempty"`
	StockDebitPendingReason *string                    `json:"stock_debit_pending_reason,omitempty" jsonschema:"Use lot_unknown or unit_unknown when the stock debit is pending."`
}

type completeStockMealInput struct {
	MealID        string `json:"meal_id" jsonschema:"UUID of the original meal with a pending debit."`
	LotID         string `json:"lot_id" jsonschema:"Explicitly identified lot UUID."`
	QuantityMilli string `json:"quantity_milli" jsonschema:"Confirmed physical quantity, written as a decimal string of thousandths. One piece is 1000."`
	QuantityUnit  string `json:"quantity_unit" jsonschema:"Original physical unit of the lot."`
}

type mcpStockDebitState struct {
	Status string         `json:"status"`
	Reason string         `json:"reason,omitempty"`
	Debit  *mcpStockDebit `json:"debit,omitempty"`
}

type recordedStockMeal struct {
	Meal       nutrition.Meal     `json:"meal"`
	StockDebit mcpStockDebitState `json:"stock_debit"`
}

type completedStockMealDebit struct {
	MealID     string             `json:"meal_id"`
	StockDebit mcpStockDebitState `json:"stock_debit"`
}

func registerStockMealTools(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	recordSchema, err := jsonschema.For[recordStockMealInput](nil)
	if err != nil {
		panic(err)
	}
	recordSchema.OneOf = []*jsonschema.Schema{
		{Required: []string{"stock_debit"}}, {Required: []string{"stock_debit_pending_reason"}},
	}
	fields := recordSchema.Properties
	fields["idempotency_key"].Pattern = operationPattern.String()
	fields["grams"].Minimum, fields["grams"].Maximum = new(float64(1)), new(float64(100000))
	fields["protein_mg_per_100g"].Minimum, fields["protein_mg_per_100g"].Maximum = new(float64(0)), new(float64(100000))
	reason := fields["stock_debit_pending_reason"]
	reason.Type, reason.Types = "string", nil
	reason.Enum = []any{"lot_unknown", "unit_unknown"}
	debit := fields["stock_debit"]
	debit.Type, debit.Types = "object", nil
	setMCPStockDebitSchema(debit.Properties)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_stock_meal",
		InputSchema: recordSchema,
		Description: "Record one confirmed meal and one stock debit atomically, or record the meal with a pending debit. " +
			"Ask for the actual eaten grams when unknown. Supply the actual stock quantity in the original lot unit separately. " +
			"Use only an explicitly identified lot. If the lot or unit is unknown, record the corresponding pending reason. Never choose between lots or infer an expiry date. " +
			"Reuse the same idempotency key and command after interruption. The returned stock status describes this original command.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordStockMealInput) (*mcp.CallToolResult, recordedStockMeal, error) {
		// Read exact integers before the SDK's float64 normalization can round them.
		var input recordStockMealInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, recordedStockMeal{}, mcpInvalidField(typeError.Field)
			}
			return nil, recordedStockMeal{}, mcpInvalidField("")
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, recordedStockMeal{}, mcpInvalidField("idempotency_key")
		}
		if (input.StockDebit == nil) == (input.StockDebitPendingReason == nil) {
			return nil, recordedStockMeal{}, mcpInvalidField("stock_debit")
		}
		command := nutrition.CreateMeal{
			Name: input.Name, Date: input.Date, Grams: input.Grams, ProductID: input.ProductID,
			CompositionVersionID: input.CompositionVersionID, ProteinMgPer100g: input.ProteinMgPer100g,
			ProteinEstimate: input.ProteinEstimate, StockDebitPendingReason: input.StockDebitPendingReason,
		}
		if input.StockDebit != nil {
			debit, err := parseMCPStockDebit(*input.StockDebit, "stock_debit.")
			if err != nil {
				return nil, recordedStockMeal{}, err
			}
			command.StockDebit = &debit
		}
		if field := normalizeCreateMeal(&command); field != "" {
			return nil, recordedStockMeal{}, mcpInvalidField(field)
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, recordedStockMeal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		meal, err := store.CreateStockMeal(ctx, account, input.IdempotencyKey, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, recordedStockMeal{}, mcpToolError(response)
		}
		// The shared idempotency receipt is the original meal. Its stock outcome
		// is determined by the accepted command, even after a pending debit is completed.
		result := recordedStockMeal{Meal: meal}
		if command.StockDebit != nil {
			result.StockDebit = stockDebitResult(nutrition.StockDebitState{Status: "completed", Debit: command.StockDebit})
		} else {
			result.StockDebit = mcpStockDebitState{Status: "pending", Reason: *command.StockDebitPendingReason}
		}
		return nil, result, nil
	})

	completeSchema, err := jsonschema.For[completeStockMealInput](nil)
	if err != nil {
		panic(err)
	}
	setMCPStockDebitSchema(completeSchema.Properties)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "complete_meal_stock_debit",
		InputSchema: completeSchema,
		Description: "Complete the stock debit for an existing meal with a pending debit. " +
			"Use the original meal ID and an explicitly confirmed lot, physical quantity and lot unit. " +
			"Use refine_stock_meal to correct the product or confirm when a historical expense occurred around a manual count. " +
			"The completion does not create or revise a meal. Repeat the same arguments after interruption.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input completeStockMealInput) (*mcp.CallToolResult, completedStockMealDebit, error) {
		id, valid := normalizeUUID(input.MealID)
		if !valid {
			return nil, completedStockMealDebit{}, mcpToolError(apiError{Code: "meal_not_found"})
		}
		debit, err := parseMCPStockDebit(mcpStockDebit{
			LotID: input.LotID, QuantityMilli: input.QuantityMilli, QuantityUnit: input.QuantityUnit,
		}, "")
		if err != nil {
			return nil, completedStockMealDebit{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, completedStockMealDebit{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, err := store.CompleteStockMealDebit(ctx, account, id, debit)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, completedStockMealDebit{}, mcpToolError(response)
		}
		return nil, completedStockMealDebit{MealID: id, StockDebit: stockDebitResult(result)}, nil
	})
}

func setMCPStockDebitSchema(fields map[string]*jsonschema.Schema) {
	fields["quantity_milli"].Pattern = `^[1-9][0-9]{0,18}$`
	fields["quantity_unit"].Enum = []any{"g", "ml", "piece"}
}

func parseMCPStockDebit(input mcpStockDebit, fieldPrefix string) (nutrition.StockDebit, error) {
	id, valid := normalizeUUID(input.LotID)
	if !valid {
		return nutrition.StockDebit{}, mcpInvalidField(fieldPrefix + "lot_id")
	}
	quantity, err := strconv.ParseInt(input.QuantityMilli, 10, 64)
	if err != nil || quantity <= 0 || strconv.FormatInt(quantity, 10) != input.QuantityMilli {
		return nutrition.StockDebit{}, mcpInvalidField(fieldPrefix + "quantity_milli")
	}
	return nutrition.StockDebit{LotID: id, QuantityMilli: quantity, QuantityUnit: input.QuantityUnit}, nil
}

func stockDebitResult(state nutrition.StockDebitState) mcpStockDebitState {
	result := mcpStockDebitState{Status: state.Status, Reason: state.Reason}
	if state.Debit != nil {
		result.Debit = &mcpStockDebit{
			LotID: state.Debit.LotID, QuantityUnit: state.Debit.QuantityUnit,
			QuantityMilli: strconv.FormatInt(state.Debit.QuantityMilli, 10),
		}
	}
	return result
}
