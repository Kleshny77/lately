package httpapi

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/healthweight"
)

const latestWeightTool = "get_latest_weight"

type mcpWeightMeasurement struct {
	Kilograms  float64   `json:"kilograms"`
	MeasuredAt time.Time `json:"measured_at"`
}

type mcpLatestWeight struct {
	Latest *mcpWeightMeasurement `json:"latest"`
}

func registerLatestWeightTool(server *mcp.Server, store *healthweight.Store, authorizedAccount func(context.Context) string) {
	server.AddTool(&mcp.Tool{
		Name:        latestWeightTool,
		Description: "Read the latest measured weight in the connected account. Returns kilograms and the measurement timestamp, or latest: null when there are no measurements.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
		OutputSchema: map[string]any{
			"type": "object", "required": []string{"latest"}, "additionalProperties": false,
			"properties": map[string]any{"latest": map[string]any{"anyOf": []any{
				map[string]any{"type": "null"},
				map[string]any{
					"type": "object", "required": []string{"kilograms", "measured_at"}, "additionalProperties": false,
					"properties": map[string]any{
						"kilograms":   map[string]any{"type": "number", "exclusiveMinimum": 0},
						"measured_at": map[string]any{"type": "string", "format": "date-time"},
					},
				},
			}}},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result := &mcp.CallToolResult{}
		if raw := req.Params.Arguments; len(raw) != 0 {
			var arguments map[string]json.RawMessage
			if err := json.Unmarshal(raw, &arguments); err != nil || arguments == nil || len(arguments) != 0 {
				result.SetError(mcpInvalidField("arguments"))
				return result, nil
			}
		}
		account := authorizedAccount(ctx)
		if account == "" {
			result.SetError(mcpToolError(apiError{Code: "storage_error"}))
			return result, nil
		}
		snapshot, err := store.Read(ctx, account, nil, nil, 1)
		if err != nil {
			result.SetError(mcpToolError(apiError{Code: "storage_error"}))
			return result, nil
		}
		var response mcpLatestWeight
		if latest := snapshot.Latest; latest != nil {
			response.Latest = &mcpWeightMeasurement{Kilograms: latest.Kilograms, MeasuredAt: latest.MeasuredAt}
		}
		body, err := json.Marshal(response)
		if err != nil {
			result.SetError(mcpToolError(apiError{Code: "storage_error"}))
			return result, nil
		}
		result.StructuredContent = json.RawMessage(body)
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(body)}}
		return result, nil
	})
}
