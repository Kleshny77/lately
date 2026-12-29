package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const maxMealItems = 12

type mealItemNeedsGrams struct {
	IdempotencyKey string  `json:"idempotency_key" jsonschema:"Stable key for this item. Reuse it when submitting the confirmed grams."`
	Name           string  `json:"name" jsonschema:"Name of the food whose eaten mass needs clarification."`
	Date           string  `json:"date" jsonschema:"Confirmed calendar date of the meal, written YYYY-MM-DD. Keep it when submitting the confirmed grams."`
	ConsumedAt     *string `json:"consumed_at,omitempty" jsonschema:"Confirmed exact time of eating in RFC 3339 with an explicit UTC offset or Z. Include only if already known and keep it when submitting the confirmed grams."`
}

type recordMealItemInput struct {
	Recording  *recordStockMealInput `json:"recording,omitempty"`
	NeedsGrams *mealItemNeedsGrams   `json:"needs_grams,omitempty"`
}

type recordMealItemsInput struct {
	Items []recordMealItemInput `json:"items"`
}

type mealItemResult struct {
	IdempotencyKey string             `json:"idempotency_key"`
	Name           string             `json:"name"`
	Date           string             `json:"date"`
	ConsumedAt     *string            `json:"consumed_at,omitempty" jsonschema:"Known time of eating returned for an item still waiting for grams."`
	Status         string             `json:"status" jsonschema:"recorded, needs_grams, rejected, or unconfirmed."`
	Recording      *recordedStockMeal `json:"recording,omitempty"`
	Error          *apiError          `json:"error,omitempty"`
}

type recordMealItemsResult struct {
	Items []mealItemResult `json:"items"`
}

type preparedMealItem struct {
	key        string
	name       string
	date       string
	consumedAt *string
	command    *nutrition.CreateMeal
}

func registerMealItemsTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead bool) {
	schema, err := jsonschema.For[recordMealItemsInput](nil)
	if err != nil {
		panic(err)
	}
	items := schema.Properties["items"]
	items.MinItems, items.MaxItems = new(1), new(maxMealItems)
	items.Items.OneOf = []*jsonschema.Schema{
		{Required: []string{"recording"}}, {Required: []string{"needs_grams"}},
	}
	items.Items.Properties["recording"] = stockMealRecordingSchema(false)
	needsGrams := items.Items.Properties["needs_grams"]
	needsGrams.Type, needsGrams.Types = "object", nil
	needsGrams.Properties["idempotency_key"].Pattern = operationPattern.String()

	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_meal_items",
		InputSchema: schema,
		Description: "Record the confirmed food items of one message independently, in the supplied order. " +
			"Use a distinct stable idempotency key for each item. Use recording only when the date and actual eaten grams are confirmed, even for foods reported by count. " +
			"For a known receipt lot already closed, use source_lot_id and matching product_id without stock_debit. Otherwise omit stock fields when not debiting. A recording with a pending stock debit still saves the food. " +
			"Use only an explicitly identified lot and the confirmed stock quantity in its original unit. " +
			"Use needs_grams when only the grams are missing. That item has no write. " + packageFirst + "Submit only the clarified item with the key, date, and any consumed_at returned for that item, even if the answer arrives on a later day. " +
			"Report recorded items and explain rejected or unconfirmed items separately. Do not retry a rejected item automatically. " +
			"After an interruption or an unconfirmed result, retry only on the same verified Lately account with the exact original item arguments and keys. " +
			"A needs_grams result describes the supplied item. Do not repeat the question for an item already clarified." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordMealItemsInput) (*mcp.CallToolResult, recordMealItemsResult, error) {
		items, err := prepareMealItems(req.Params.Arguments)
		if err != nil {
			return nil, recordMealItemsResult{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, recordMealItemsResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result := recordMealItemsResult{Items: make([]mealItemResult, 0, len(items))}
		var recorded []nutrition.Meal
		for _, item := range items {
			outcome := recordMealItem(ctx, store, account, item)
			result.Items = append(result.Items, outcome)
			if outcome.Recording != nil {
				recorded = append(recorded, outcome.Recording.Meal)
			}
		}
		return foodDayAfterWrite(ctx, store, account, canRead, result, recorded...), result, nil
	})
}

func prepareMealItems(args json.RawMessage) ([]preparedMealItem, error) {
	// Use the original JSON for the same integer parsing as the single-item tool.
	var input recordMealItemsInput
	if err := json.Unmarshal(args, &input); err != nil {
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			return nil, mcpInvalidField(typeError.Field)
		}
		return nil, mcpInvalidField("")
	}
	if len(input.Items) == 0 || len(input.Items) > maxMealItems {
		return nil, mcpInvalidField("items")
	}
	items := make([]preparedMealItem, 0, len(input.Items))
	keys := make(map[string]struct{}, len(input.Items))
	for index, row := range input.Items {
		var item preparedMealItem
		switch {
		case (row.Recording == nil) == (row.NeedsGrams == nil):
			return nil, mcpInvalidField(fmt.Sprintf("items[%d]", index))
		case row.Recording != nil:
			command, err := mealRecordingCommand(*row.Recording, false)
			if err != nil {
				return nil, err
			}
			item = preparedMealItem{key: row.Recording.IdempotencyKey, name: command.Name, date: command.Date, command: &command}
		default:
			item = preparedMealItem{
				key: row.NeedsGrams.IdempotencyKey, name: strings.TrimSpace(row.NeedsGrams.Name),
				date: row.NeedsGrams.Date, consumedAt: row.NeedsGrams.ConsumedAt,
			}
			if !operationPattern.MatchString(item.key) {
				return nil, mcpInvalidField(fmt.Sprintf("items[%d].needs_grams.idempotency_key", index))
			}
			if !validMealName(item.name) {
				return nil, mcpInvalidField(fmt.Sprintf("items[%d].needs_grams.name", index))
			}
			if !validDate(item.date) {
				return nil, mcpInvalidField(fmt.Sprintf("items[%d].needs_grams.date", index))
			}
			consumedAt, valid := parseMealConsumedAt(item.consumedAt)
			if _, err := nutrition.NormalizeMealConsumedAt(consumedAt); !valid || err != nil {
				return nil, mcpInvalidField(fmt.Sprintf("items[%d].needs_grams.consumed_at", index))
			}
		}
		if _, duplicate := keys[item.key]; duplicate {
			return nil, mcpInvalidField(fmt.Sprintf("items[%d].idempotency_key", index))
		}
		keys[item.key] = struct{}{}
		items = append(items, item)
	}
	return items, nil
}

func recordMealItem(ctx context.Context, store *nutrition.Store, account string, item preparedMealItem) mealItemResult {
	result := mealItemResult{IdempotencyKey: item.key, Name: item.name, Date: item.date, Status: "needs_grams"}
	if item.command == nil {
		result.ConsumedAt = item.consumedAt
		return result
	}

	command := *item.command
	var meal nutrition.Meal
	var err error
	if command.StockDebit != nil || command.StockDebitPendingReason != nil {
		meal, err = store.CreateStockMeal(ctx, account, item.key, command)
	} else {
		meal, err = store.Create(ctx, account, item.key, command)
	}
	if err != nil {
		status, response := apiErrorResponse(err)
		result.Status = "rejected"
		if status >= http.StatusInternalServerError {
			result.Status = "unconfirmed"
		}
		result.Error = &response
		return result
	}
	recording := stockMealRecording(meal, command)
	result.Status = "recorded"
	result.Recording = &recording
	return result
}
