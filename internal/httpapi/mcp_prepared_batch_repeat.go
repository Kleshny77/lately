package httpapi

import (
	"context"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const preparedBatchRepeatToolName = "resolve_prepared_batch_repeat"
const confirmPreparedBatchRepeatToolName = "confirm_prepared_batch_repeat"

type preparedBatchRepeatInput struct {
	Name          string `json:"name,omitempty" jsonschema:"Exact dish name to resolve a familiar recipe or list prior preparations when no source batch is identified."`
	SourceBatchID string `json:"source_batch_id,omitempty" jsonschema:"UUID of the source already identified by the owner or selected from matching preparations."`
	SameRecipe    bool   `json:"same_recipe,omitempty" jsonschema:"Use with name only when the owner explicitly asked to use the same recipe."`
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
		{Required: []string{"name"}, Not: &jsonschema.Schema{Required: []string{"source_batch_id"}}},
		{Required: []string{"source_batch_id"}, Not: &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
			{Required: []string{"name"}},
			{Required: []string{"same_recipe"}},
		}}},
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        preparedBatchRepeatToolName,
		InputSchema: schema,
		Description: "Resolve a familiar recipe or list prior preparations with an exact name, or preview a repeat from a source identified by the owner. " +
			"Use a known source from the owner's context directly. Otherwise pass the exact dish name. " +
			"A short repeat previews the familiar recipe after at least three saved preparations with the same proven products and quantities, only if all matching history agrees. " +
			"When the owner explicitly says it is the same recipe but no source ID is already known, pass name and same_recipe=true. " +
			"An explicit repeat previews even a single known recipe if all matching history agrees. " +
			"If source options are returned instead of a preview, ask one short question about the recipe or source. An empty list means no named preparation is known. " +
			"Reuse only quantities and products from the selected source. Never invent a recipe, assume a new yield, or substitute a different product. " +
			"Only matched ingredients identify an eligible lot. Other statuses need clarification, new stock or confirmed composition. " +
			"Quantities are decimal strings in thousandths of the original units. The preview does not prepare food, debit stock, or record eating.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input preparedBatchRepeatInput) (*mcp.CallToolResult, preparedBatchRepeatResult, error) {
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, preparedBatchRepeatResult{}, mcpToolError(apiError{Code: "storage_error"})
		}
		sourceID := input.SourceBatchID
		if sourceID == "" {
			source, matched, err := store.ResolvePreparedRecipeSource(ctx, account, input.Name, input.SameRecipe)
			if err != nil {
				_, response := apiErrorResponse(err)
				return nil, preparedBatchRepeatResult{}, mcpToolError(response)
			}
			if matched {
				sourceID = source.ID
			}
		}
		if sourceID == "" {
			sources, err := store.FindPreparedBatchSources(ctx, account, input.Name)
			if err != nil {
				_, response := apiErrorResponse(err)
				return nil, preparedBatchRepeatResult{}, mcpToolError(response)
			}
			return nil, preparedBatchRepeatResult{Sources: &sources}, nil
		}
		plan, err := store.PreviewPreparedBatchRepeat(ctx, account, sourceID)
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

type confirmPreparedBatchRepeatInput struct {
	SourceBatchID  string          `json:"source_batch_id" jsonschema:"UUID of the source in the preview shown to the owner."`
	Confirmed      bool            `json:"confirmed" jsonschema:"True only after the owner confirms this exact list of ingredients and quantities."`
	IdempotencyKey string          `json:"idempotency_key" jsonschema:"Reuse this key to retry the same confirmation through MCP or REST."`
	Ingredients    []mcpStockDebit `json:"ingredients" jsonschema:"The matched lots, quantities and units in the confirmed preview."`
	YieldGrams     *int            `json:"yield_grams,omitempty" jsonschema:"Mass of the newly prepared dish, only when measured for this preparation."`
}

type confirmedPreparedBatchRepeat struct {
	ID                string                          `json:"id"`
	Name              string                          `json:"name"`
	PreparedAt        time.Time                       `json:"prepared_at"`
	YieldGrams        *int                            `json:"yield_grams,omitempty"`
	RemainingFraction nutrition.PreparedBatchFraction `json:"remaining_fraction"`
	Ingredients       []mcpStockDebit                 `json:"ingredients"`
}

func registerConfirmPreparedBatchRepeatTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	schema, err := jsonschema.For[confirmPreparedBatchRepeatInput](nil)
	if err != nil {
		panic(err)
	}
	fields := schema.Properties
	fields["source_batch_id"].MinLength = new(1)
	fields["idempotency_key"].Pattern = operationPattern.String()
	fields["ingredients"].MinItems, fields["ingredients"].MaxItems = new(1), new(100)
	setMCPStockDebitSchema(fields["ingredients"].Items.Properties)
	yield := fields["yield_grams"]
	yield.Type, yield.Types = "integer", nil
	yield.Minimum, yield.Maximum = new(float64(1)), new(float64(100000))
	mcp.AddTool(server, &mcp.Tool{
		Name:        confirmPreparedBatchRepeatToolName,
		InputSchema: schema,
		Description: "Record one repeated preparation and debit its ingredients atomically. " +
			"First show the owner the matched ingredients and quantities from resolve_prepared_batch_repeat. " +
			"Only after the owner explicitly confirms that plan, pass confirmed=true with the same source, lot IDs, quantities and units. " +
			"If the plan changes, show the updated preview and ask for confirmation again. Leave yield_grams unset unless measured for the new batch. " +
			"Reuse the same idempotency key and arguments after interruption on the same account. Cooking does not record eating.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input confirmPreparedBatchRepeatInput) (*mcp.CallToolResult, confirmedPreparedBatchRepeat, error) {
		if !input.Confirmed {
			return nil, confirmedPreparedBatchRepeat{}, mcpInvalidField("confirmed")
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, confirmedPreparedBatchRepeat{}, mcpInvalidField("idempotency_key")
		}
		ingredients := make([]nutrition.StockDebit, 0, len(input.Ingredients))
		for _, ingredient := range input.Ingredients {
			debit, err := parseMCPStockDebit(ingredient, "ingredients.")
			if err != nil {
				return nil, confirmedPreparedBatchRepeat{}, err
			}
			ingredients = append(ingredients, debit)
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, confirmedPreparedBatchRepeat{}, mcpToolError(apiError{Code: "storage_error"})
		}
		batch, err := store.RepeatPreparedBatch(ctx, account, input.IdempotencyKey, input.SourceBatchID, nutrition.RepeatPreparedBatch{
			YieldGrams: input.YieldGrams, Ingredients: ingredients,
		})
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, confirmedPreparedBatchRepeat{}, mcpToolError(response)
		}
		receipt := confirmedPreparedBatchRepeat{
			ID: batch.ID, Name: batch.Name, PreparedAt: batch.PreparedAt, YieldGrams: batch.YieldGrams,
			RemainingFraction: batch.RemainingFraction,
			Ingredients:       make([]mcpStockDebit, 0, len(batch.Ingredients)),
		}
		for _, item := range batch.Ingredients {
			receipt.Ingredients = append(receipt.Ingredients, mcpStockDebit{
				LotID: item.LotID, QuantityMilli: strconv.FormatInt(item.QuantityMilli, 10), QuantityUnit: item.QuantityUnit,
			})
		}
		return nil, receipt, nil
	})
}
