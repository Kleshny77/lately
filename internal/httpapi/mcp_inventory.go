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

type recordManualPurchaseInput struct {
	IdempotencyKey string                   `json:"idempotency_key" jsonschema:"Key for this purchase. Reuse it only to retry the exact same purchase through MCP or REST."`
	ProductID      string                   `json:"product_id,omitempty" jsonschema:"Existing confirmed product UUID. Supply exactly one of product_id or product."`
	Product        *nutrition.CreateProduct `json:"product,omitempty" jsonschema:"Confirmed full product identity. Supply exactly one of product or product_id; do not invent a brand, barcode or package size."`
	PurchasedAt    time.Time                `json:"purchased_at" jsonschema:"Actual owner-confirmed purchase timestamp with UTC offset. Future purchases are rejected."`
	QuantityMilli  int64                    `json:"quantity_milli" jsonschema:"Actual quantity purchased in thousandths of quantity_unit. For example two pieces is 2000. This is independent of package size."`
	QuantityUnit   string                   `json:"quantity_unit" jsonschema:"Actual purchased unit: g, ml, or piece."`
}

func registerManualPurchaseTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	schema, err := jsonschema.For[recordManualPurchaseInput](nil)
	if err != nil {
		panic(err)
	}
	schema.OneOf = []*jsonschema.Schema{{Required: []string{"product_id"}}, {Required: []string{"product"}}}
	schema.Properties["product_id"].MinLength = new(1)
	schema.Properties["idempotency_key"].Pattern = operationPattern.String()
	schema.Properties["quantity_milli"].Minimum = new(float64(1))
	schema.Properties["quantity_milli"].Maximum = new(float64(maxMCPSafeInteger))
	schema.Properties["quantity_unit"].Enum = []any{"g", "ml", "piece"}
	product := schema.Properties["product"]
	product.Type, product.Types = "object", nil
	product.Required = []string{"name", "identity"}
	identity := product.Properties["identity"]
	identity.Type, identity.Types = "object", nil
	identity.AnyOf = []*jsonschema.Schema{{Required: []string{"gtin"}}, {Required: []string{"variant"}}}
	variant := identity.Properties["variant"]
	variant.Type, variant.Types = "object", nil
	quantity := variant.Properties["package_quantity_milli"]
	quantity.Minimum, quantity.Maximum = new(float64(1)), new(float64(maxMCPSafeInteger))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_manual_purchase",
		InputSchema: schema,
		Description: "Record an explicitly stated purchase without a receipt, adding stock and queuing nutrient research. " +
			"Require actual purchase date, quantity, unit and exactly one confirmed product_id or complete product identity. " +
			"Ask one clarifying question when those facts or the exact variant are undetermined. A purchase never records eating. " +
			"Quantity bought and package size are separate. Reuse the same idempotency_key and arguments after interruption, including retries through REST. " +
			"Nutrient research uses configured background providers; do not invent nutrient values or claim the research has completed.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordManualPurchaseInput) (*mcp.CallToolResult, nutrition.StockLot, error) {
		// Keep exact original integers rather than the SDK's float64-normalized values.
		var input recordManualPurchaseInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, nutrition.StockLot{}, mcpInvalidField(typeError.Field)
			}
			return nil, nutrition.StockLot{}, mcpInvalidField("")
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, nutrition.StockLot{}, mcpInvalidField("idempotency_key")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.StockLot{}, mcpToolError(apiError{Code: "storage_error"})
		}
		lot, _, err := store.ReceiveManualStockLot(ctx, account, input.IdempotencyKey, nutrition.CreateManualStockLot{
			ProductID: input.ProductID, Product: input.Product, PurchasedAt: input.PurchasedAt,
			QuantityMilli: input.QuantityMilli, QuantityUnit: input.QuantityUnit,
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.StockLot{}, mcpToolError(response)
		}
		return nil, lot, nil
	})
}
