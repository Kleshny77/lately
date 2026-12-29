package httpapi

import (
	"context"
	"fmt"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/nutrition"
)

const (
	openStockBundleTool = "open_stock_bundle"
	finishStockLotTool  = "finish_stock_lot"
)

type mcpStockLotCommand struct {
	LotID          string `json:"lot_id" jsonschema:"Exact lot UUID from a confirmed stock selection."`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"Stable key for this action. Reuse it only with the original arguments on the same account."`
	Confirmed      bool   `json:"confirmed" jsonschema:"True only if the owner explicitly confirmed this action for this exact lot."`
}

type mcpOpenStockBundleInput struct {
	mcpStockLotCommand
	Components []mcpStockBundleComponent `json:"components" jsonschema:"All confirmed components in one complete bundle. Never guess a product, unit, or quantity."`
}

type mcpStockBundleComponent struct {
	ProductID     string `json:"product_id" jsonschema:"Existing card UUID of this exact component."`
	QuantityMilli string `json:"quantity_milli" jsonschema:"Verified quantity in thousandths of the component's unit as a decimal string."`
	QuantityUnit  string `json:"quantity_unit"`
}

type mcpOpenedStockBundle struct {
	ParentLotID string                          `json:"parent_lot_id"`
	Components  []mcpOpenedStockBundleComponent `json:"components"`
}

type mcpOpenedStockBundleComponent struct {
	LotID string `json:"lot_id"`
	mcpStockBundleComponent
}

func stockLotCommandSchema[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["idempotency_key"].Pattern = operationPattern.String()
	schema.Properties["confirmed"].Enum = []any{true}
	return schema
}

func confirmedStockLot(input mcpStockLotCommand) (string, error) {
	if !input.Confirmed {
		return "", mcpInvalidField("confirmed")
	}
	if !operationPattern.MatchString(input.IdempotencyKey) {
		return "", mcpInvalidField("idempotency_key")
	}
	lot, valid := normalizeUUID(input.LotID)
	if !valid {
		return "", mcpInvalidField("lot_id")
	}
	return lot, nil
}

func registerStockBundleTools(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	schema := stockLotCommandSchema[mcpOpenStockBundleInput]()
	components := schema.Properties["components"]
	components.MinItems, components.MaxItems = new(2), new(nutrition.MaxStockBundleComponents)
	setMCPStockDebitSchema(components.Items.Properties)
	mcp.AddTool(server, &mcp.Tool{
		Name:        openStockBundleTool,
		InputSchema: schema,
		Description: "Open one explicitly confirmed bundle from stock and trace its known components as independent lots. " +
			"Use the exact original lot and confirmed cards and quantities for the complete contents. Do not record a purchase or a meal for opening a bundle. " +
			"Use the resulting component lot IDs for subsequent stock debits. Retry only with the exact same arguments and key.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input mcpOpenStockBundleInput) (*mcp.CallToolResult, mcpOpenedStockBundle, error) {
		lotID, err := confirmedStockLot(input.mcpStockLotCommand)
		if err != nil {
			return nil, mcpOpenedStockBundle{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, mcpOpenedStockBundle{}, mcpToolError(apiError{Code: "storage_error"})
		}
		command := nutrition.OpenStockBundleInput{Components: make([]nutrition.StockBundleComponent, len(input.Components))}
		for i, component := range input.Components {
			product, valid := normalizeUUID(component.ProductID)
			if !valid {
				return nil, mcpOpenedStockBundle{}, mcpInvalidField(fmt.Sprintf("components[%d].product_id", i))
			}
			amount, err := strconv.ParseInt(component.QuantityMilli, 10, 64)
			if err != nil || amount < 1 || strconv.FormatInt(amount, 10) != component.QuantityMilli {
				return nil, mcpOpenedStockBundle{}, mcpInvalidField(fmt.Sprintf("components[%d].quantity_milli", i))
			}
			command.Components[i] = nutrition.StockBundleComponent{ProductID: product, QuantityMilli: amount, QuantityUnit: component.QuantityUnit}
		}
		opened, _, err := store.OpenStockBundle(ctx, account, input.IdempotencyKey, lotID, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, mcpOpenedStockBundle{}, mcpToolError(response)
		}
		result := mcpOpenedStockBundle{ParentLotID: opened.ParentLotID, Components: make([]mcpOpenedStockBundleComponent, len(opened.Components))}
		for i, lot := range opened.Components {
			result.Components[i] = mcpOpenedStockBundleComponent{LotID: lot.ID, mcpStockBundleComponent: mcpStockBundleComponent{
				ProductID:     command.Components[i].ProductID,
				QuantityMilli: strconv.FormatInt(lot.ReceivedQuantityMilli, 10),
				QuantityUnit:  lot.QuantityUnit,
			}}
		}
		return nil, result, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        finishStockLotTool,
		InputSchema: stockLotCommandSchema[mcpStockLotCommand](),
		Description: "Close a particular lot after the owner explicitly says they finished that exact pack or component. " +
			"Use for the physical stock correction when the mass of the last portion is unknown. Do not create a meal, change previous meals, or infer the final portion from the old balance. " +
			packageFirst + "Clarify the lot if more than one matches. Retry only with the same arguments and key.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input mcpStockLotCommand) (*mcp.CallToolResult, nutrition.FinishedStockLot, error) {
		lotID, err := confirmedStockLot(input)
		if err != nil {
			return nil, nutrition.FinishedStockLot{}, err
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.FinishedStockLot{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, _, err := store.FinishStockLot(ctx, account, input.IdempotencyKey, lotID)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.FinishedStockLot{}, mcpToolError(response)
		}
		return nil, result, nil
	})
}
