package httpapi

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/nutrition"
)

const currentInventoryToolName = "get_current_inventory"

type currentInventoryInput struct {
	Mode             string `json:"mode,omitempty" jsonschema:"Omit for available stock. Use review to inspect bounded uncertain lots and physical observations separately."`
	Query            string `json:"query,omitempty" jsonschema:"Leave empty for the current list. Use a product name, common category, or exact variant, such as a labelled sugar-free drink and its package size."`
	Limit            int    `json:"limit,omitempty" jsonschema:"Maximum number of rows to return. Omit for the default."`
	Offset           int    `json:"offset,omitempty" jsonschema:"Use next_offset from the previous page with the same mode and query. Compare revision before combining pages."`
	ExpectedRevision string `json:"expected_revision,omitempty" jsonschema:"Revision from the previous page. If stock changed, restart the list."`
}

func registerCurrentInventoryTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: currentInventoryToolName,
		Description: "Read a compact current-inventory list, or search the same stock by product or category. " +
			"Use this first for today's recorded stock and recipe suggestions. Unreceived purchases are outside this result. Quantities are decimal strings in thousandths of the stated unit. " +
			"Use the reported status. If results are ambiguous, incomplete, unverified, or require a check, never guess which product or lot was used. " +
			"Use mode=review to inspect uncertain lots and physical observations on the same revision. Review quantities are observations or recorded balances and must not be added to available stock. Use explain_current_stock to review the movements for a specific balance and resolve_current_stock for historical lot evidence. " +
			"Purchase history alone does not establish available stock. A verified stock identity does not certify nutrition values. Compare revision before combining pages; restart if it changed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input currentInventoryInput) (*mcp.CallToolResult, nutrition.CurrentInventorySnapshot, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.CurrentInventorySnapshot{}, mcpToolError(apiError{Code: "storage_error"})
		}
		result, err := store.ReadCurrentInventory(ctx, account, nutrition.CurrentInventoryRequest{
			Mode: input.Mode, Query: input.Query, Limit: input.Limit, Offset: input.Offset, ExpectedRevision: input.ExpectedRevision,
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.CurrentInventorySnapshot{}, mcpToolError(response)
		}
		return nil, result, nil
	})
}
