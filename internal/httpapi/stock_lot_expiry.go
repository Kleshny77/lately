package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

type stockLotExpiryFields struct {
	ExpiresOn         json.RawMessage `json:"expires_on"`
	ExpectedExpiresOn json.RawMessage `json:"expected_expires_on"`
}

func (input stockLotExpiryFields) command() (nutrition.SetStockLotExpiry, string) {
	var result nutrition.SetStockLotExpiry
	if err := json.Unmarshal(input.ExpiresOn, &result.ExpiresOn); err != nil {
		return nutrition.SetStockLotExpiry{}, "expires_on"
	}
	if err := json.Unmarshal(input.ExpectedExpiresOn, &result.ExpectedExpiresOn); err != nil {
		return nutrition.SetStockLotExpiry{}, "expected_expires_on"
	}
	return result, ""
}

func (a api) setStockLotExpiry(w http.ResponseWriter, r *http.Request, account string) {
	id, valid := normalizeUUID(r.PathValue("id"))
	if !valid {
		writeError(w, nutrition.ErrStockLotNotFound)
		return
	}
	var fields stockLotExpiryFields
	if !readJSON(w, r, &fields, 4096) {
		return
	}
	input, field := fields.command()
	if field != "" {
		invalid(w, field)
		return
	}
	lot, err := a.store.SetStockLotExpiry(r.Context(), account, id, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lot)
}

type setStockLotExpiryInput struct {
	LotID             string  `json:"lot_id" jsonschema:"ID of the identified stock lot."`
	ExpiresOn         *string `json:"expires_on" jsonschema:"Confirmed use-by or best-before date for that package in YYYY-MM-DD. Use null to clear a date only when explicitly correcting it."`
	ExpectedExpiresOn *string `json:"expected_expires_on" jsonschema:"Current saved date for this exact lot, or null if its date is unknown."`
}

type stockLotExpiryResult struct {
	LotID     string  `json:"lot_id"`
	ExpiresOn *string `json:"expires_on"`
}

func registerStockLotExpiryTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "set_stock_lot_expiry",
		Description: "Save or correct the use-by or best-before date of the exact package linked to this stock lot. " +
			"Use a legible photo or a date explicitly confirmed for that package. Use the same date for multiple packages only when all share that marking. " +
			"A manufacturing date, lot code or duration alone is insufficient. Leave the date unknown if the marking requires an exact time or has an unclear meaning. " +
			"Don't infer a date from a catalog, purchase date or stock age. A missing date does not block recording a purchase. " +
			"Use the saved date as expected_expires_on and refresh the lot after a conflict. An identical retry is safe.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input setStockLotExpiryInput) (*mcp.CallToolResult, stockLotExpiryResult, error) {
		id, valid := normalizeUUID(input.LotID)
		if !valid {
			return nil, stockLotExpiryResult{}, mcpToolError(apiError{Code: "stock_lot_not_found"})
		}
		var fields stockLotExpiryFields
		if err := json.Unmarshal(req.Params.Arguments, &fields); err != nil {
			return nil, stockLotExpiryResult{}, mcpInvalidField("")
		}
		command, field := fields.command()
		if field != "" {
			return nil, stockLotExpiryResult{}, mcpInvalidField(field)
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, stockLotExpiryResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		lot, err := store.SetStockLotExpiry(ctx, account, id, command)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, stockLotExpiryResult{}, mcpToolError(response)
		}
		return nil, stockLotExpiryResult{LotID: lot.ID, ExpiresOn: lot.ExpiresOn}, nil
	})
}
