package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const (
	mcpReadTokenPrefix  = "mcp_read_"
	mcpWriteTokenPrefix = "mcp_write_"
	mcpCredentialSize   = 32
	maxMCPRequestBytes  = 16 << 10
	maxMCPSafeInteger   = 1<<53 - 1
)

type getMealInput struct {
	MealID string `json:"meal_id" jsonschema:"UUID of the meal to read"`
}

type getMealResult struct {
	nutrition.Meal
	ConfirmedProteinSourceURL string `json:"confirmed_protein_source_url,omitempty" jsonschema:"Source of the confirmed protein in the meal's saved composition. Show the full link when asked or in meal details."`
}

type correctMealPortionInput struct {
	MealID         string `json:"meal_id" jsonschema:"UUID of the meal to correct"`
	Grams          int    `json:"grams" jsonschema:"New portion in grams from 1 through 100000. An eligible direct gram-for-gram debit on an active lot follows the corrected mass."`
	Revision       int64  `json:"revision" jsonschema:"Current revision of the meal"`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"Key for this specific correction. Reuse it only to retry the exact same command."`
}

// NewMealMCPHandler chooses the available tools from the credential on each request.
func NewMealMCPHandler(store *nutrition.Store, account string, readTokenHash, writeTokenHash *[sha256.Size]byte) http.Handler {
	authorizedAccount := func(context.Context) string { return account }
	var readTransport, writeTransport http.Handler
	if readTokenHash != nil {
		readTransport = newMealMCPTransport(store, authorizedAccount, true, false, false, "")
	}
	if writeTokenHash != nil {
		writeTransport = newMealMCPTransport(store, authorizedAccount, false, true, false, "")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !validMCPOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		token, ok := bearerToken(r)
		switch {
		case ok && readTokenHash != nil && validMCPToken(token, mcpReadTokenPrefix, *readTokenHash):
			readTransport.ServeHTTP(privateMCPResponse{w}, r)
		case ok && writeTokenHash != nil && validMCPToken(token, mcpWriteTokenPrefix, *writeTokenHash):
			writeTransport.ServeHTTP(privateMCPResponse{w}, r)
		default:
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, apiError{Code: "unauthorized"})
		}
	})
}

func newMealMCPTransport(store *nutrition.Store, authorizedAccount func(context.Context) string, canRead, canWrite, canInventoryWrite bool, webOrigin string) http.Handler {
	server := newMealMCPServer()
	registerMealMCPTools(server, store, authorizedAccount, canRead, canWrite, canInventoryWrite, webOrigin)
	return streamableMealMCP(server)
}

func registerMealMCPTools(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead, canWrite, canInventoryWrite bool, webOrigin string) {
	if canRead {
		registerMealReadTool(server, store, authorizedAccount)
		registerDailyProteinChangeTool(server, store, authorizedAccount, webOrigin)
		registerListMealsForDateTool(server, store, authorizedAccount)
		registerWakeFoodDayTool(server, store, authorizedAccount)
	}
	if canWrite {
		registerMealWriteTool(server, store, authorizedAccount, canRead, canInventoryWrite)
		registerPieceMealTool(server, store, authorizedAccount, canRead)
	}
	if canRead && canWrite {
		registerRepeatMealTool(server, store, authorizedAccount)
	}
	if canInventoryWrite {
		registerManualPurchaseTool(server, store, authorizedAccount)
		registerCurrentStockTool(server, store, authorizedAccount)
		registerPackageTool(server, store, authorizedAccount)
		registerCurrentInventoryTool(server, store, authorizedAccount)
		registerExplainCurrentStockTool(server, store, authorizedAccount)
		registerPreparedBatchRepeatTool(server, store, authorizedAccount)
		registerStockLotExpiryTool(server, store, authorizedAccount)
		registerStockBundleTools(server, store, authorizedAccount)
	}
	if canWrite && canInventoryWrite {
		registerPreparedMealPortionTool(server, store, authorizedAccount, canRead)
		registerStockMealTools(server, store, authorizedAccount, canRead)
		registerComponentStockMealTools(server, store, authorizedAccount, canRead)
		registerMealTimeCorrectionTool(server, store, authorizedAccount, canRead)
		registerMealItemsTool(server, store, authorizedAccount, canRead)
		registerRefineStockMealTool(server, store, authorizedAccount, canRead)
	}
}

func registerMealReadTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_meal",
		Description: "Read an existing meal by its ID, including its portion, protein and revision. Mark protein estimates as estimates. Show the full source link on request or in meal details when available.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getMealInput) (*mcp.CallToolResult, getMealResult, error) {
		id, valid := normalizeUUID(input.MealID)
		if !valid {
			return nil, getMealResult{}, errors.New("meal_not_found")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, getMealResult{}, errors.New("storage_error")
		}
		meal, err := store.Meal(ctx, account, id)
		if errors.Is(err, nutrition.ErrNotFound) {
			return nil, getMealResult{}, errors.New("meal_not_found")
		}
		if err != nil {
			return nil, getMealResult{}, errors.New("storage_error")
		}
		sourceURL, err := store.MealConfirmedProteinSource(ctx, account, meal)
		if err != nil {
			return nil, getMealResult{}, errors.New("storage_error")
		}
		return nil, getMealResult{Meal: meal, ConfirmedProteinSourceURL: sourceURL}, nil
	})
}

func registerMealWriteTool(server *mcp.Server, store *nutrition.Store, authorizedAccount func(context.Context) string, canRead, canInventoryWrite bool) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "correct_meal_portion",
		Description: "Change the portion of an existing meal. For eligible newly created direct gram-for-gram debits on an active lot, adjust the stock debit too; insufficient stock rejects the correction without changes. Changing linked stock requires inventory:write. Other debits stay unchanged. For a retry, send the same meal ID, revision, grams and idempotency key. Resolve a revision conflict before sending a new correction." + foodDayAfterWriteDescription,
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ correctMealPortionInput) (*mcp.CallToolResult, nutrition.Meal, error) {
		// The SDK normalizes JSON numbers through float64. Read the original
		// arguments before using an integer as a compare-and-set precondition.
		var input correctMealPortionInput
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) {
				return nil, nutrition.Meal{}, mcpInvalidField(typeError.Field)
			}
			return nil, nutrition.Meal{}, mcpInvalidField("")
		}
		id, valid := normalizeUUID(input.MealID)
		if !valid {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "meal_not_found"})
		}
		if !operationPattern.MatchString(input.IdempotencyKey) {
			return nil, nutrition.Meal{}, mcpInvalidField("idempotency_key")
		}
		correction := nutrition.CorrectPortion{Grams: input.Grams, Revision: input.Revision}
		if field := invalidPortionField(correction); field != "" {
			return nil, nutrition.Meal{}, mcpInvalidField(field)
		}
		// Keep the updated revision in the interoperable JSON integer range.
		if correction.Revision >= maxMCPSafeInteger {
			return nil, nutrition.Meal{}, mcpInvalidField("revision")
		}
		account := authorizedAccount(ctx)
		if account == "" {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "storage_error"})
		}
		var meal nutrition.Meal
		var err error
		if canInventoryWrite {
			meal, err = store.Correct(ctx, account, input.IdempotencyKey, id, correction)
		} else {
			meal, err = store.CorrectWithoutInventory(ctx, account, input.IdempotencyKey, id, correction)
		}
		if errors.Is(err, nutrition.ErrInventoryWriteRequired) {
			return nil, nutrition.Meal{}, mcpToolError(apiError{Code: "inventory_write_required"})
		}
		if err != nil {
			_, response := apiErrorResponse(err)
			return nil, nutrition.Meal{}, mcpToolError(response)
		}
		return foodDayAfterWrite(ctx, store, account, canRead, meal, meal), meal, nil
	})
}

func mcpInvalidField(field string) error {
	return mcpToolError(apiError{Code: "invalid_request", Field: field})
}

func mcpToolError(response apiError) error {
	body, err := json.Marshal(response)
	if err != nil {
		return errors.New(`{"code":"storage_error"}`)
	}
	return errors.New(string(body))
}

func newMealMCPServer() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "lately", Version: "0.1.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
}

func streamableMealMCP(server *mcp.Server) http.Handler {
	// The SDK rejects non-loopback Host headers on loopback listeners.
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxMCPRequestBytes,
		PropagateRequestCancellation: true,
	})
}

// The SDK sets its caching policy when selecting a response format.
// Enforce no-store at commit because MCP carries the same data as REST.
type privateMCPResponse struct{ http.ResponseWriter }

func (w privateMCPResponse) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.ResponseWriter.WriteHeader(status)
}

func (w privateMCPResponse) Write(body []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	return w.ResponseWriter.Write(body)
}

func (w privateMCPResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func validMCPOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return len(origins) == 1 && origins[0] == scheme+"://"+r.Host
}

func validMCPToken(token, prefix string, expected [sha256.Size]byte) bool {
	secret, ok := strings.CutPrefix(token, prefix)
	if !ok || len(secret) != base64.RawURLEncoding.EncodedLen(mcpCredentialSize) {
		return false
	}
	var decoded [mcpCredentialSize]byte
	if n, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(secret)); err != nil || n != len(decoded) {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(digest[:], expected[:]) == 1
}
