package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/diary"
)

const (
	diaryDayToolName       = "get_diary_day"
	maxMCPDiaryResultBytes = 256 << 10
)

type mcpDiaryDayEntry struct {
	ID         string   `json:"id"`
	Events     []string `json:"events"`
	Transcript *string  `json:"transcript,omitempty"`
}

type mcpDiaryDay struct {
	Date      string             `json:"date"`
	Entries   []mcpDiaryDayEntry `json:"entries"`
	NextAfter *string            `json:"next_after"`
}

type mcpDiaryDayInput struct {
	date  string
	after *string
	limit int
}

func registerDiaryDayTool(server *mcp.Server, store *diary.Store, authorizedAccount func(context.Context) string, includeTranscript bool) {
	// Check raw arguments here so validation errors contain field names only.
	server.AddTool(&mcp.Tool{
		Name:        diaryDayToolName,
		Description: "Read confirmed diary events for one calendar date. The response includes the original text only when permitted. Use next_after with the same date to read the next page.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
		InputSchema: map[string]any{
			"type": "object", "required": []string{"date"}, "additionalProperties": false,
			"properties": map[string]any{
				"date":  map[string]any{"type": "string", "format": "date", "description": "Calendar date in YYYY-MM-DD"},
				"after": map[string]any{"type": "string", "format": "uuid", "description": "The previous page's next_after for the same date"},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": diary.MaxDayEntriesLimit, "default": defaultDiaryDayLimit},
			},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		input, invalidField := readMCPDiaryDayInput(req.Params.Arguments)
		if invalidField != "" {
			return diaryToolError(mcpInvalidField(invalidField)), nil
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return diaryToolError(mcpToolError(apiError{Code: "storage_error"})), nil
		}
		page, err := store.DayEntries(ctx, account, input.date, input.after, input.limit)
		switch {
		case errors.Is(err, diary.ErrInvalidDate):
			return diaryToolError(mcpInvalidField("date")), nil
		case errors.Is(err, diary.ErrInvalidID):
			return diaryToolError(mcpInvalidField("after")), nil
		case err != nil:
			return diaryToolError(mcpToolError(apiError{Code: "storage_error"})), nil
		}
		entries := make([]mcpDiaryDayEntry, len(page.Entries))
		for i, entry := range page.Entries {
			entries[i] = mcpDiaryDayEntry{ID: entry.ID, Events: entry.Events}
			if includeTranscript {
				entries[i].Transcript = new(entry.Transcript)
			}
		}
		return diaryDayResult(mcpDiaryDay{Date: input.date, Entries: entries, NextAfter: page.NextAfter}), nil
	})
}

func readMCPDiaryDayInput(raw json.RawMessage) (mcpDiaryDayInput, string) {
	input := mcpDiaryDayInput{limit: defaultDiaryDayLimit}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return input, "arguments"
	}
	seen := make(map[string]bool, 3)
	for decoder.More() {
		tok, err := decoder.Token()
		field, isString := tok.(string)
		if err != nil || !isString || seen[field] {
			return input, "arguments"
		}
		seen[field] = true
		var dst any
		switch field {
		case "date":
			dst = &input.date
		case "after":
			input.after = new(string)
			dst = input.after
		case "limit":
			input.limit = 0
			dst = &input.limit
		default:
			return input, "arguments"
		}
		if err := decoder.Decode(dst); err != nil {
			return input, field
		}
	}
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return input, "arguments"
	}
	if !seen["date"] {
		return input, "date"
	}
	if input.limit < 1 || input.limit > diary.MaxDayEntriesLimit {
		return input, "limit"
	}
	return input, ""
}

func diaryDayResult(day mcpDiaryDay) *mcp.CallToolResult {
	body, err := json.Marshal(day)
	if err != nil {
		return diaryToolError(mcpToolError(apiError{Code: "storage_error"}))
	}
	oversized := errors.New(`{"code":"result_too_large","message":"Reduce limit. If one entry is still too large, open it in Lately."}`)
	if len(body) > maxMCPDiaryResultBytes {
		return diaryToolError(oversized)
	}
	result := &mcp.CallToolResult{
		StructuredContent: json.RawMessage(body),
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
	// Count both channels, including the JSON escaping of the text content.
	wire, err := json.Marshal(result)
	if err != nil {
		return diaryToolError(mcpToolError(apiError{Code: "storage_error"}))
	}
	if len(wire) > maxMCPDiaryResultBytes {
		return diaryToolError(oversized)
	}
	return result
}

func diaryToolError(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}
