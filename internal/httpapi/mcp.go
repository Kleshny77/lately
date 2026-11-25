package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/nutrition"
)

const (
	mcpReadTokenPrefix    = "mcp_read_"
	mcpReadCredentialSize = 32
	maxMCPRequestBytes    = 16 << 10
)

type getMealInput struct {
	MealID string `json:"meal_id" jsonschema:"UUID of the meal to read"`
}

// NewMealMCPHandler exposes a single read operation for a trusted local account.
func NewMealMCPHandler(store *nutrition.Store, account string, readTokenHash [sha256.Size]byte) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "lately", Version: "0.1.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_meal",
		Description: "Read an existing meal by its ID, including its portion, protein and revision.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getMealInput) (*mcp.CallToolResult, nutrition.Meal, error) {
		id, valid := normalizeMealID(input.MealID)
		if !valid {
			return nil, nutrition.Meal{}, errors.New("meal_not_found")
		}
		meal, err := store.Meal(ctx, account, id)
		if errors.Is(err, nutrition.ErrNotFound) {
			return nil, nutrition.Meal{}, errors.New("meal_not_found")
		}
		if err != nil {
			return nil, nutrition.Meal{}, errors.New("storage_error")
		}
		return nil, meal, nil
	})
	// The SDK rejects non-loopback Host headers on loopback listeners.
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxMCPRequestBytes,
		PropagateRequestCancellation: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !validMCPOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		token, ok := bearerToken(r)
		if !ok || !validMCPReadToken(token, readTokenHash) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, apiError{Code: "unauthorized"})
			return
		}
		transport.ServeHTTP(privateMCPResponse{w}, r)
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

func validMCPReadToken(token string, expected [sha256.Size]byte) bool {
	secret, ok := strings.CutPrefix(token, mcpReadTokenPrefix)
	if !ok || len(secret) != base64.RawURLEncoding.EncodedLen(mcpReadCredentialSize) {
		return false
	}
	var decoded [mcpReadCredentialSize]byte
	if n, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(secret)); err != nil || n != len(decoded) {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(digest[:], expected[:]) == 1
}
