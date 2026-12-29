package httpapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

const recordReceiptLabelTool = "record_receipt_label"

type receiptLabelPanel struct {
	Side string `json:"side" jsonschema:"Side of the photographed package: front, back, or side."`
	Text string `json:"text" jsonschema:"Verbatim readable text from that photo, including units and the basis of any nutrient quantities. Omit unreadable text."`
}

type recordReceiptLabelInput struct {
	LotID          string                    `json:"lot_id" jsonschema:"Exact receipt lot UUID obtained from resolve_current_stock."`
	IdempotencyKey string                    `json:"idempotency_key" jsonschema:"Stable key for this label. Reuse it only for the exact same arguments."`
	Identity       nutrition.ProductIdentity `json:"identity" jsonschema:"GTIN and complete variant transcribed from this exact photographed package. Never infer them from the receipt, a similar product, or the internet."`
	Panels         []receiptLabelPanel       `json:"panels" jsonschema:"Readable panels of this exact photographed package."`
}

type receiptLabelResult struct {
	ReadingID string `json:"reading_id"`
	ProductID string `json:"product_id"`
	LotID     string `json:"lot_id"`
}

func registerReceiptLabelTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, origin string) {
	schema, err := jsonschema.For[recordReceiptLabelInput](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["idempotency_key"].Pattern = operationPattern.String()
	identity := schema.Properties["identity"]
	identity.Required = []string{"gtin", "variant"}
	identity.Properties["gtin"].MinLength = new(8)
	variant := identity.Properties["variant"]
	variant.Type, variant.Types = "object", nil
	quantity := variant.Properties["package_quantity_milli"]
	quantity.Minimum, quantity.Maximum = new(float64(1)), new(float64(maxMCPSafeInteger))
	variant.Properties["package_unit"].Enum = []any{"g", "ml", "piece"}
	panels := schema.Properties["panels"]
	panels.MinItems, panels.MaxItems = new(1), new(6)
	panels.Items.Properties["side"].Enum = []any{"front", "back", "side"}
	panels.Items.Properties["text"].MinLength = new(1)
	panels.Items.Properties["text"].MaxLength = new(8000)

	mcp.AddTool(server, &mcp.Tool{
		Name:        recordReceiptLabelTool,
		InputSchema: schema,
		Description: "Save package label evidence from photos supplied by the owner for a specific existing receipt lot. Use only a lot ID obtained from resolve_current_stock and explicitly identify the photographed package. " +
			"Transcribe the actual GTIN, complete variant, and readable panel text directly from the photos. Do not invent missing text, barcode, nutrient quantities, brand or size. " +
			"If multiple lots could match the photo, or necessary package details are unreadable, ask one focused question instead of guessing. " +
			"This saves label evidence for the existing receipt. It does not record another purchase or meal, deduct stock, or confirm nutrient values. Reuse the same key and arguments after interruption.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ recordReceiptLabelInput) (*mcp.CallToolResult, receiptLabelResult, error) {
		// Preserve the original integer package quantity through SDK validation.
		var input recordReceiptLabelInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, receiptLabelResult{}, mcpInvalidField(typeError.Field)
			}
			return nil, receiptLabelResult{}, mcpInvalidField("")
		}
		lotID, valid := normalizeUUID(input.LotID)
		if !valid {
			return nil, receiptLabelResult{}, mcpInvalidField("lot_id")
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, receiptLabelResult{}, mcpInvalidField("idempotency_key")
		}
		if _, valid := nutrition.CanonicalProductGTIN(input.Identity.GTIN); !valid || input.Identity.Variant == nil {
			return nil, receiptLabelResult{}, mcpInvalidField("identity")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, receiptLabelResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		readingInput := nutrition.PackageReadingInput{
			PackageRevision: "chat-label",
			Identity:        input.Identity,
			Panels:          make([]packagelabel.Panel, len(input.Panels)),
		}
		for i, panel := range input.Panels {
			readingInput.Panels[i] = packagelabel.Panel{Side: panel.Side, Text: panel.Text}
		}
		reading, err := store.RecordReceiptLotLabel(ctx, account, input.IdempotencyKey, lotID, origin, readingInput)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, receiptLabelResult{}, mcpToolError(response)
		}
		return nil, receiptLabelResult{ReadingID: reading.ID, ProductID: reading.ProductID, LotID: lotID}, nil
	})
}
