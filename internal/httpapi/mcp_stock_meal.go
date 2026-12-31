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
	SourceLotID             *string                    `json:"source_lot_id,omitempty" jsonschema:"Exact receipt lot from lookup_package_portion for nutrition only, including after closure. Requires matching product_id. Omit when debiting stock."`
	IdempotencyKey          string                     `json:"idempotency_key" jsonschema:"Reuse this key and the same command after an interrupted response or to retry through REST."`
	Name                    string                     `json:"name" jsonschema:"Confirmed meal name."`
	Date                    string                     `json:"date" jsonschema:"Confirmed calendar date of the meal, written YYYY-MM-DD."`
	ConsumedAt              *string                    `json:"consumed_at,omitempty" jsonschema:"Confirmed exact time of eating, in RFC 3339 with an explicit UTC offset or Z. Omit if unknown. Never infer it from the date or the current time."`
	Grams                   int                        `json:"grams" jsonschema:"Confirmed eaten mass in grams. A new direct gram debit equal to this mass follows later portion corrections while the lot is active; other debits remain independent."`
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

type checkedStockMealRecording struct {
	Status    string             `json:"status" jsonschema:"confirmed means the original command committed. unconfirmed means no matching receipt was visible at the time of this check."`
	Recording *recordedStockMeal `json:"recording,omitempty"`
}

type completedStockMealDebit struct {
	MealID     string             `json:"meal_id"`
	StockDebit mcpStockDebitState `json:"stock_debit"`
}

func stockMealRecordingSchema(requireStockDebit bool) *jsonschema.Schema {
	recordSchema, err := jsonschema.For[recordStockMealInput](nil)
	if err != nil {
		panic(err)
	}
	if requireStockDebit {
		delete(recordSchema.Properties, "source_lot_id")
		recordSchema.OneOf = []*jsonschema.Schema{
			{Required: []string{"stock_debit"}}, {Required: []string{"stock_debit_pending_reason"}},
		}
	} else {
		recordSchema.Not = &jsonschema.Schema{Required: []string{"stock_debit", "stock_debit_pending_reason"}}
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
	return recordSchema
}

func registerStockMealTools(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	recordSchema := stockMealRecordingSchema(true)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_stock_meal",
		InputSchema: recordSchema,
		Description: "Record one confirmed meal and one stock debit atomically, or record the meal with a pending debit. " +
			packageFirst + "Supply the actual stock quantity in the original lot unit separately. " +
			"Use only an explicitly identified lot. If the lot or unit is unknown, record the corresponding pending reason. Never choose between lots or infer an expiry date. " +
			"After interruption, use check_stock_meal_recording or retry only after confirming that the same Lately account is connected. " +
			"Send the exact original arguments, including the original idempotency key. If the account, arguments or key are uncertain, do not retry. " +
			"The returned stock status describes this original command." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordStockMealInput) (*mcp.CallToolResult, recordedStockMeal, error) {
		operation, command, err := parseStockMealRecording(req.Params.Arguments)
		if err != nil {
			return nil, recordedStockMeal{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, recordedStockMeal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		meal, err := store.CreateStockMeal(ctx, account, operation, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, recordedStockMeal{}, mcpToolError(response)
		}
		recording := stockMealRecording(meal, command)
		return foodDayAfterWrite(ctx, store, account, canRead, recording, meal), recording, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "check_stock_meal_recording",
		InputSchema: recordSchema,
		Description: "Check whether a previous record_stock_meal command committed after a connection problem. " +
			"Use the same Lately account after reconnecting. Send the retained original arguments and idempotency key exactly as they were sent. " +
			"If the account, original arguments or key are unknown, do not guess or automatically submit another recording. " +
			"A confirmed result contains the original receipt, including the stock state when it was saved. " +
			"An unconfirmed result means the server has no receipt yet; the original request may still commit. " +
			"Only retry on the same account with the exact same arguments and key." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordStockMealInput) (*mcp.CallToolResult, checkedStockMealRecording, error) {
		operation, command, err := parseStockMealRecording(req.Params.Arguments)
		if err != nil {
			return nil, checkedStockMealRecording{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, checkedStockMealRecording{}, mcpToolError(apiError{Code: "storage_error"})
		}
		meal, err := store.StockMealRecording(ctx, account, operation, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, checkedStockMealRecording{}, mcpToolError(response)
		}
		if meal == nil {
			return nil, checkedStockMealRecording{Status: "unconfirmed"}, nil
		}
		recording := stockMealRecording(*meal, command)
		result := checkedStockMealRecording{Status: "confirmed", Recording: &recording}
		return foodDayAfterWrite(ctx, store, account, canRead, result, *meal), result, nil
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

func parseStockMealRecording(args json.RawMessage) (string, nutrition.CreateMeal, error) {
	// Read exact integers before the SDK's float64 normalization can round them.
	var input recordStockMealInput
	if err := json.Unmarshal(args, &input); err != nil {
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			return "", nutrition.CreateMeal{}, mcpInvalidField(typeError.Field)
		}
		return "", nutrition.CreateMeal{}, mcpInvalidField("")
	}
	command, err := mealRecordingCommand(input, true)
	return input.IdempotencyKey, command, err
}

func mealRecordingCommand(input recordStockMealInput, requireStockDebit bool) (nutrition.CreateMeal, error) {
	if !operationPattern.MatchString(input.IdempotencyKey) {
		return nutrition.CreateMeal{}, mcpInvalidField("idempotency_key")
	}
	hasDebit, hasPendingDebit := input.StockDebit != nil, input.StockDebitPendingReason != nil
	if (hasDebit && hasPendingDebit) || (requireStockDebit && !hasDebit && !hasPendingDebit) {
		return nutrition.CreateMeal{}, mcpInvalidField("stock_debit")
	}
	consumedAt, valid := parseMealConsumedAt(input.ConsumedAt)
	if !valid {
		return nutrition.CreateMeal{}, mcpInvalidField("consumed_at")
	}
	command := nutrition.CreateMeal{
		Name: input.Name, Date: input.Date, ConsumedAt: consumedAt, Grams: input.Grams, ProductID: input.ProductID,
		CompositionVersionID: input.CompositionVersionID, ProteinMgPer100g: input.ProteinMgPer100g,
		ProteinEstimate: input.ProteinEstimate, StockDebitPendingReason: input.StockDebitPendingReason,
	}
	if input.SourceLotID != nil {
		id, ok := normalizeUUID(*input.SourceLotID)
		if !ok || requireStockDebit || hasDebit || hasPendingDebit || input.ProductID == nil {
			return nutrition.CreateMeal{}, mcpInvalidField("source_lot_id")
		}
		command.SourceLotID = id
	}
	if input.StockDebit != nil {
		debit, err := parseMCPStockDebit(*input.StockDebit, "stock_debit.")
		if err != nil {
			return nutrition.CreateMeal{}, err
		}
		command.StockDebit = &debit
	}
	if field := normalizeCreateMeal(&command); field != "" {
		return nutrition.CreateMeal{}, mcpInvalidField(field)
	}
	return command, nil
}

func stockMealRecording(meal nutrition.Meal, command nutrition.CreateMeal) recordedStockMeal {
	// The receipt stores the original meal. Its stock outcome comes from the
	// accepted command, even when a pending debit has since been completed.
	if command.StockDebit != nil {
		debit := nutrition.StockDebitState{Status: "completed", Debit: command.StockDebit}
		return recordedStockMeal{Meal: meal, StockDebit: stockDebitResult(debit)}
	}
	if command.StockDebitPendingReason != nil {
		return recordedStockMeal{Meal: meal, StockDebit: mcpStockDebitState{Status: "pending", Reason: *command.StockDebitPendingReason}}
	}
	return recordedStockMeal{Meal: meal, StockDebit: mcpStockDebitState{Status: "not_requested"}}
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
