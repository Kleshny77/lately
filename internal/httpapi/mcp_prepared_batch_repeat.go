package httpapi

import (
	"context"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const preparedBatchRepeatToolName = "resolve_prepared_batch_repeat"

type preparedBatchRepeatInput struct {
	Name          string `json:"name,omitempty" jsonschema:"Exact dish name to list prior preparations when no source batch is identified."`
	SourceBatchID string `json:"source_batch_id,omitempty" jsonschema:"UUID of the source already identified by the owner or selected from matching preparations."`
}

type preparedBatchRepeatResult struct {
	Sources *[]nutrition.PreparedBatchSource `json:"sources,omitempty"`
	Preview *preparedBatchRepeatMCPPreview   `json:"preview,omitempty"`
}

type preparedBatchRepeatMCPPreview struct {
	Source      nutrition.PreparedBatchSource      `json:"source"`
	Ingredients []preparedBatchRepeatMCPIngredient `json:"ingredients"`
}

type preparedBatchRepeatMCPIngredient struct {
	ProductID     string `json:"product_id,omitempty"`
	Name          string `json:"name,omitempty"`
	QuantityMilli string `json:"quantity_milli"`
	QuantityUnit  string `json:"quantity_unit"`
	Status        string `json:"status"`
	LotID         string `json:"lot_id,omitempty"`
	ExpiryStatus  string `json:"expiry_status,omitempty"`
}

func registerPreparedBatchRepeatTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	schema, err := jsonschema.For[preparedBatchRepeatInput](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["name"].MinLength = new(1)
	schema.Properties["source_batch_id"].MinLength = new(1)
	schema.OneOf = []*jsonschema.Schema{
		{Required: []string{"name"}},
		{Required: []string{"source_batch_id"}},
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        preparedBatchRepeatToolName,
		InputSchema: schema,
		Description: "Read a bounded list of previous preparations with an exact name, or preview a repeat from a source identified by the owner. " +
			"Use a known source from the owner's context directly. Without an identified source, report the exact-name matches or the empty list. " +
			"Reuse only quantities and products from the selected source. Never invent a recipe, assume a new yield, or substitute a different product. " +
			"Only matched ingredients identify an eligible lot. Other statuses need clarification, new stock or confirmed composition. " +
			"Quantities are decimal strings in thousandths of the original units. The preview does not prepare food, debit stock, or record eating.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input preparedBatchRepeatInput) (*mcp.CallToolResult, preparedBatchRepeatResult, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, preparedBatchRepeatResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		if input.Name != "" {
			sources, err := store.FindPreparedBatchSources(ctx, account, input.Name)
			if err != nil {
				_, response := apiErrorResponse(err)
				return nil, preparedBatchRepeatResult{}, mcpToolError(response)
			}
			return nil, preparedBatchRepeatResult{Sources: &sources}, nil
		}
		plan, err := store.PreviewPreparedBatchRepeat(ctx, account, input.SourceBatchID)
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, preparedBatchRepeatResult{}, mcpToolError(response)
		}
		preview := preparedBatchRepeatMCPPreview{
			Source:      plan.Source,
			Ingredients: make([]preparedBatchRepeatMCPIngredient, 0, len(plan.Ingredients)),
		}
		for _, ingredient := range plan.Ingredients {
			preview.Ingredients = append(preview.Ingredients, preparedBatchRepeatMCPIngredient{
				ProductID: ingredient.ProductID, Name: ingredient.Name,
				QuantityMilli: strconv.FormatInt(ingredient.QuantityMilli, 10), QuantityUnit: ingredient.QuantityUnit,
				Status: ingredient.Status, LotID: ingredient.LotID, ExpiryStatus: ingredient.ExpiryStatus,
			})
		}
		return nil, preparedBatchRepeatResult{Preview: &preview}, nil
	})
}
