package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

type resolveCurrentStockInput struct {
	Query                 string `json:"query" jsonschema:"Product name and, when known, exact package size with g, ml or piece. Supply product words, not a guessed lot ID."`
	IncludeHistoricalLots bool   `json:"include_historical_lots,omitempty" jsonschema:"Use only to identify a lot for an already recorded meal when a manual count has superseded the old lot balance."`
}

func registerCurrentStockTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "resolve_current_stock",
		Description: "Find supporting lot evidence for a named product. For the compact current list and category search, use get_current_inventory first. " +
			"Matched identifies the product, not the lot physically used. If multiple lots remain, ask which lot before recording a debit. " +
			"For an unresolved receipt package, request one label photo only if the current request requires that exact package for a debit. When the owner supplies a photo for a specific receipt lot, use record_receipt_label with the lot ID and the exact details read from the photo. " +
			"Count observations are the latest dated physical counts for their labels and units, not guaranteed current quantities or lot assignments. " +
			"Purchase history alone does not establish available stock. Needs_check means the stock remains uncertain. " +
			"Historical lots are separate evidence for correcting a past meal, never available stock. Do not select among several historical lots without confirmation. " +
			"Expiry status compares the saved package date with expiry_as_of, the local inventory day. " +
			"Lots whose date is today remain available if otherwise eligible; mention that their date is today. " +
			"Use expiry_checks as a separate review list, not available stock. Unknown means the lot has no saved date. " +
			"Quantities are decimal strings in thousandths of the stated unit.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input resolveCurrentStockInput) (*mcp.CallToolResult, nutrition.CurrentStockResolution, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.CurrentStockResolution{}, mcpToolError(apiError{Code: "storage_error"})
		}
		findStock := store.ResolveCurrentStock
		if input.IncludeHistoricalLots {
			findStock = store.ResolveStockForMealCorrection
		}
		result, err := findStock(ctx, account, input.Query)
		if errors.Is(err, nutrition.ErrInvalidPurchasedProductQuery) {
			return nil, nutrition.CurrentStockResolution{}, mcpInvalidField("query")
		}
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.CurrentStockResolution{}, mcpToolError(response)
		}
		var content []mcp.Content
		if result.NeedsPackagePhoto {
			content = append(content, &mcp.TextContent{
				Text: "The purchase is saved. The receipt and barcode do not yet identify a verified package. " +
					"Do not substitute another package or lot. Only if the user wants a stock debit that needs this exact package, ask once for a photo of the label. " +
					"For a stock or purchase lookup, report that the package is unverified and leave the purchase as saved.",
			})
		}
		if len(result.UnlinkedReceiptLots) > 0 {
			var message strings.Builder
			message.WriteString("Received receipt lots with a known recorded remainder (up to 10). These lots lack a confirmed product card. Report quantities as tracked receipt stock. Avoid selecting these lots for product-matched debits. All quantities, including package sizes, are in thousandths of the stated unit.")
			for _, lot := range result.UnlinkedReceiptLots {
				fmt.Fprintf(&message, "\n- %q: %s %s (expiry status %s)", lot.Name, lot.QuantityMilli, lot.QuantityUnit, lot.ExpiryStatus)
				if lot.Variant != nil {
					fmt.Fprintf(&message, ", package size %d %s", lot.Variant.PackageQuantityMilli, lot.Variant.PackageUnit)
				}
			}
			content = append(content, &mcp.TextContent{Text: message.String()})
		}
		if len(result.ReceiptLabelLots) > 0 {
			var message strings.Builder
			message.WriteString("Receipt-lot identities requiring package-label verification (up to 10). These IDs identify the existing receipt, not available stock. Match the exact photographed variant to the receipt; if several lots could match, ask which lot. Use record_receipt_label only with the verified lot ID and actual details read from the package photo, never copy the receipt identity as photo evidence.")
			for _, lot := range result.ReceiptLabelLots {
				variant := lot.Identity.Variant
				fmt.Fprintf(&message, "\n- %q, lot_id=%s, receipt GTIN=%s, receipt variant=%q %q, package size %d %s (in thousandths)",
					lot.Name, lot.LotID, lot.Identity.GTIN, variant.Brand, variant.Name, variant.PackageQuantityMilli, variant.PackageUnit)
			}
			content = append(content, &mcp.TextContent{Text: message.String()})
		}
		if len(result.HistoricalReceiptNames) > 0 {
			var message strings.Builder
			message.WriteString("Original matching receipt names (up to 5). Treat these as purchase history. The physical count is separate and does not assign a quantity to any receipt name.")
			for _, name := range result.HistoricalReceiptNames {
				fmt.Fprintf(&message, "\n- %q", name)
			}
			content = append(content, &mcp.TextContent{Text: message.String()})
		}
		if len(content) > 0 {
			return &mcp.CallToolResult{Content: content}, result, nil
		}
		return nil, result, nil
	})
}

type explainCurrentStockInput struct {
	Name         string `json:"name" jsonschema:"Exact stored stock name. Resolve the product or physical count first when its stock name is uncertain."`
	QuantityUnit string `json:"quantity_unit" jsonschema:"Physical stock unit: g, ml, or piece."`
}

func registerExplainCurrentStockTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "explain_current_stock",
		Description: "Explain the current physical stock for one exact stored name and unit. " +
			"Start with the latest physical count when present and add signed min/max movement totals. Without a count, use the tracked lot balances. " +
			"New lots bought and received after the count contribute their net remaining quantity. Their debits are already included. " +
			"Possible meal debits and ambiguous late lot registrations may affect the two bounds differently. When the lower bound is clamped, use zero; when totals are absent, the amount is unknown. " +
			"Pending timing refers to separately tracked expenses with an identified lot in this group; it is not deducted. Recipe availability applies its own expiry rules. " +
			"Amounts are decimal strings in thousandths of the stated unit.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input explainCurrentStockInput) (*mcp.CallToolResult, nutrition.StockBalanceExplanation, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.StockBalanceExplanation{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, err := store.ExplainCurrentStock(ctx, account, input.Name, input.QuantityUnit)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.StockBalanceExplanation{}, mcpToolError(response)
		}
		return nil, result, nil
	})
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
