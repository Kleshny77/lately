package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const (
	recordComponentStockMealTool = "record_component_stock_meal"
	checkComponentStockMealTool  = "check_component_stock_meal_recording"
	maxStockMealComponents       = 100
)

type recordComponentStockMealInput struct {
	IdempotencyKey   string                  `json:"idempotency_key" jsonschema:"Stable key for this meal and its components. Reuse it only with the exact original arguments under the same account."`
	Name             string                  `json:"name" jsonschema:"Confirmed meal name."`
	Date             string                  `json:"date" jsonschema:"Confirmed calendar date of the meal, written YYYY-MM-DD."`
	ConsumedAt       *string                 `json:"consumed_at,omitempty" jsonschema:"Confirmed exact time of eating in RFC 3339 with explicit offset or Z. Omit if unknown."`
	Grams            int                     `json:"grams" jsonschema:"Confirmed eaten mass of the whole meal in grams."`
	ProteinMgPer100g *int                    `json:"protein_mg_per_100g,omitempty" jsonschema:"Known protein of the whole meal per 100 g in milligrams. Omit if unknown."`
	Components       []mcpStockMealComponent `json:"components" jsonschema:"Ordered ingredients of this meal whose stock use should be recorded or reviewed."`
}

type mcpStockMealComponent struct {
	Name  string                  `json:"name" jsonschema:"Confirmed ingredient name."`
	Debit *mcpStockComponentDebit `json:"stock_debit,omitempty" jsonschema:"Omit when the physical quantity or exact lot needs checking."`
}

type mcpStockComponentDebit struct {
	mcpStockDebit
	ExpectedRemainingMilli string `json:"expected_remaining_milli" jsonschema:"The selected lot’s quantity_milli from get_current_inventory or resolve_current_stock. Use a decimal string in thousandths of the lot unit."`
}

type mcpComponentStockMealResult struct {
	Meal       nutrition.Meal                 `json:"meal"`
	Components []mcpComponentStockMealOutcome `json:"components"`
}

type mcpComponentStockMealOutcome struct {
	Name string `json:"name"`
	mcpStockDebitState
}

type checkedComponentStockMeal struct {
	Status    string                       `json:"status" jsonschema:"confirmed means the original command committed. unconfirmed means no matching receipt was visible at the time of this check."`
	Recording *mcpComponentStockMealResult `json:"recording,omitempty"`
}

func componentStockMealSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[recordComponentStockMealInput](nil)
	if err != nil {
		panic(err)
	}
	fields := schema.Properties
	fields["idempotency_key"].Pattern = operationPattern.String()
	fields["grams"].Minimum, fields["grams"].Maximum = new(float64(1)), new(float64(100000))
	fields["protein_mg_per_100g"].Minimum, fields["protein_mg_per_100g"].Maximum = new(float64(0)), new(float64(100000))
	list := fields["components"]
	list.MinItems, list.MaxItems = new(1), new(maxStockMealComponents)
	debit := list.Items.Properties["stock_debit"]
	debit.Type, debit.Types = "object", nil
	setMCPStockDebitSchema(debit.Properties)
	debit.Properties["expected_remaining_milli"].Pattern = `^(0|[1-9][0-9]{0,18})$`
	return schema
}

func registerComponentStockMealTools(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	schema := componentStockMealSchema()
	mcp.AddTool(server, &mcp.Tool{
		Name:        recordComponentStockMealTool,
		InputSchema: schema,
		Description: "Record one confirmed meal with separate ingredient stock amounts. Use for ingredients taken directly from stock. " +
			"For a portion of an already recorded prepared batch, use its prepared-meal workflow to avoid debiting the raw ingredients again. " +
			"Only supply a debit for a confirmed lot or a single unambiguous eligible lot returned by get_current_inventory or resolve_current_stock. Use that lot's quantity_milli for expected_remaining_milli. Never guess a lot, quantity or unit. " +
			"A missing debit or a conflicting stock balance leaves that ingredient pending, while the meal and valid debits are saved. " +
			"Report each pending ingredient separately. Do not retry pending ingredients by creating another meal. " +
			"After an interruption, check or retry only with the exact original arguments and key on the same verified account." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordComponentStockMealInput) (*mcp.CallToolResult, mcpComponentStockMealResult, error) {
		operation, input, err := parseComponentStockMeal(req.Params.Arguments)
		if err != nil {
			return nil, mcpComponentStockMealResult{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, mcpComponentStockMealResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		recorded, err := store.CreateComponentStockMeal(ctx, account, operation, input)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, mcpComponentStockMealResult{}, mcpToolError(response)
		}
		receipt := componentStockMealResult(recorded)
		return foodDayAfterWrite(ctx, store, account, canRead, receipt, recorded.Meal), receipt, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        checkComponentStockMealTool,
		InputSchema: schema,
		Description: "Check whether a previous record_component_stock_meal command committed. " +
			"Send the exact retained original arguments and key on the same Lately account. " +
			"Confirmed includes the original meal and ingredient outcomes. Unconfirmed means the receipt is not visible yet, so the original request may still commit. " +
			"Do not retry or guess if the original account, arguments or key are uncertain." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordComponentStockMealInput) (*mcp.CallToolResult, checkedComponentStockMeal, error) {
		operation, input, err := parseComponentStockMeal(req.Params.Arguments)
		if err != nil {
			return nil, checkedComponentStockMeal{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, checkedComponentStockMeal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		recorded, err := store.ComponentStockMealRecording(ctx, account, operation, input)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, checkedComponentStockMeal{}, mcpToolError(response)
		}
		if recorded == nil {
			return nil, checkedComponentStockMeal{Status: "unconfirmed"}, nil
		}
		receipt := componentStockMealResult(*recorded)
		result := checkedComponentStockMeal{Status: "confirmed", Recording: &receipt}
		return foodDayAfterWrite(ctx, store, account, canRead, result, recorded.Meal), result, nil
	})
}

func parseComponentStockMeal(args json.RawMessage) (string, nutrition.CreateComponentStockMeal, error) {
	var input recordComponentStockMealInput
	if err := json.Unmarshal(args, &input); err != nil {
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			return "", nutrition.CreateComponentStockMeal{}, mcpInvalidField(typeError.Field)
		}
		return "", nutrition.CreateComponentStockMeal{}, mcpInvalidField("")
	}
	meal, err := mealRecordingCommand(recordStockMealInput{
		IdempotencyKey: input.IdempotencyKey, Name: input.Name, Date: input.Date,
		ConsumedAt: input.ConsumedAt, Grams: input.Grams, ProteinMgPer100g: input.ProteinMgPer100g,
	}, false)
	if err != nil {
		return "", nutrition.CreateComponentStockMeal{}, err
	}
	if len(input.Components) == 0 || len(input.Components) > maxStockMealComponents {
		return "", nutrition.CreateComponentStockMeal{}, mcpInvalidField("components")
	}
	command := nutrition.CreateComponentStockMeal{
		Meal: meal, Components: make([]nutrition.ComponentStockInput, len(input.Components)),
	}
	for i, component := range input.Components {
		command.Components[i].Name = component.Name
		if component.Debit != nil {
			field := fmt.Sprintf("components[%d].stock_debit.", i)
			debit, err := parseMCPStockDebit(component.Debit.mcpStockDebit, field)
			if err != nil {
				return "", nutrition.CreateComponentStockMeal{}, err
			}
			expected, err := strconv.ParseInt(component.Debit.ExpectedRemainingMilli, 10, 64)
			if err != nil || expected < 0 || strconv.FormatInt(expected, 10) != component.Debit.ExpectedRemainingMilli {
				return "", nutrition.CreateComponentStockMeal{}, mcpInvalidField(field + "expected_remaining_milli")
			}
			command.Components[i].Debit = &debit
			command.Components[i].ExpectedRemainingMilli = &expected
		}
	}
	return input.IdempotencyKey, command, nil
}

func componentStockMealResult(recorded nutrition.ComponentStockMeal) mcpComponentStockMealResult {
	result := mcpComponentStockMealResult{
		Meal: recorded.Meal, Components: make([]mcpComponentStockMealOutcome, len(recorded.Components)),
	}
	for i, component := range recorded.Components {
		result.Components[i] = mcpComponentStockMealOutcome{
			Name: component.Name,
			mcpStockDebitState: stockDebitResult(nutrition.StockDebitState{
				Status: string(component.Status), Reason: string(component.Reason), Debit: component.Debit,
			}),
		}
	}
	return result
}
