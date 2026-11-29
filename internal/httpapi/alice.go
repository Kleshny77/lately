package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"unicode/utf8"

	"lately/internal/alice"
	"lately/internal/mcpauth"
)

const (
	AliceGrantPath         = "/v1/alice/grant"
	AliceWebhookPath       = "/alice/webhook"
	aliceProtocolVersion   = "1.0"
	aliceWebhookBodyLimit  = 32 << 10
	aliceMessageIDMax      = 99_999_999
	aliceLinkConfirmed     = "Связь с аккаунтом Lately подтверждена."
	aliceLinkDisabled      = "Связь с аккаунтом Lately не включена."
	aliceLinkAuthorization = "Откройте Lately, чтобы подключить аккаунт."
)

type aliceTokenVerifier interface {
	Verify(context.Context, string) (mcpauth.Principal, error)
}

type aliceGrantInput struct {
	Enabled bool `json:"enabled"`
}

type aliceSpeechResponse struct {
	Text       string `json:"text"`
	EndSession bool   `json:"end_session"`
}

type aliceWebhookResponse struct {
	Version             string               `json:"version"`
	Response            *aliceSpeechResponse `json:"response,omitempty"`
	StartAccountLinking *struct{}            `json:"start_account_linking,omitempty"`
}

// NewAliceHandler serves the configured skill and its first-party consent operation.
func NewAliceHandler(sessions sessions, verifier aliceTokenVerifier, grants *alice.GrantStore, binding alice.Binding) http.Handler {
	app := api{sessions: sessions}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+AliceGrantPath, app.withSession(func(w http.ResponseWriter, r *http.Request, account string) {
		var enabled *bool
		if !readGrantField(w, r, "enabled", &enabled) {
			return
		}
		if enabled == nil {
			invalid(w, "enabled")
			return
		}
		err := grants.SetEnabled(r.Context(), account, binding, *enabled)
		switch {
		case errors.Is(err, alice.ErrGrantDenied):
			writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
		case err != nil:
			writeError(w, err)
		default:
			writeJSON(w, http.StatusOK, aliceGrantInput{Enabled: *enabled})
		}
	}))
	mux.HandleFunc("POST "+AliceWebhookPath, func(w http.ResponseWriter, r *http.Request) {
		canLink, valid := readAliceWebhook(w, r, binding.SkillID)
		if !valid {
			invalid(w, "body")
			return
		}
		token, ok := bearerToken(r)
		var principal mcpauth.Principal
		var err error
		if ok {
			principal, err = verifier.Verify(r.Context(), token)
		}
		if !ok || err != nil || principal.Issuer != binding.Issuer || principal.ClientID != binding.ClientID ||
			!slices.Contains(principal.Scopes, alice.ScopeInvoke) {
			if canLink {
				writeJSON(w, http.StatusOK, aliceWebhookResponse{Version: aliceProtocolVersion, StartAccountLinking: new(struct{})})
			} else {
				writeAliceSpeech(w, aliceLinkAuthorization)
			}
			return
		}
		_, err = grants.Resolve(r.Context(), binding, principal.Subject)
		switch {
		case errors.Is(err, alice.ErrGrantDenied):
			writeAliceSpeech(w, aliceLinkDisabled)
		case err != nil:
			writeError(w, err)
		default:
			writeAliceSpeech(w, aliceLinkConfirmed)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func writeAliceSpeech(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusOK, aliceWebhookResponse{
		Version: aliceProtocolVersion, Response: &aliceSpeechResponse{Text: message},
	})
}

func readAliceWebhook(w http.ResponseWriter, r *http.Request, expectedSkill string) (canLink, valid bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, aliceWebhookBodyLimit))
	if err != nil || !utf8.Valid(body) {
		return false, false
	}
	request, ok := aliceJSONObject(body)
	if !ok {
		return false, false
	}
	var version string
	if json.Unmarshal(request["version"], &version) != nil || version != aliceProtocolVersion {
		return false, false
	}
	session, ok := aliceJSONObject(request["session"])
	if !ok {
		return false, false
	}
	var skillID, sessionID string
	var messageID *int
	if json.Unmarshal(session["skill_id"], &skillID) != nil || skillID != expectedSkill ||
		json.Unmarshal(session["session_id"], &sessionID) != nil || !alice.ValidProtocolID(sessionID) ||
		json.Unmarshal(session["message_id"], &messageID) != nil || messageID == nil || *messageID < 0 || *messageID > aliceMessageIDMax {
		return false, false
	}
	meta, _ := aliceJSONObject(request["meta"])
	interfaces, _ := aliceJSONObject(meta["interfaces"])
	_, canLink = aliceJSONObject(interfaces["account_linking"])
	return canLink, true
}

func aliceJSONObject(raw []byte) (map[string]json.RawMessage, bool) {
	// Validate exact protocol keys without treating provider extensions as commands.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[name] != nil {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	if closeToken, err := decoder.Token(); err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return nil, false
	}
	return fields, true
}
