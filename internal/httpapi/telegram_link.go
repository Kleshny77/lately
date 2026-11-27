package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"lately/internal/accounts"
)

const TelegramLinkPath = "/v1/auth/telegram/link"
const telegramLinkBodyLimitBytes = 32 * 1024

type telegramAccountLinker interface {
	LinkTelegram(context.Context, string, string, *accounts.TelegramInitDataVerifier) error
}

// NewTelegramLinkHandler serves the opt-in link operation with first-party sessions.
func NewTelegramLinkHandler(linker telegramAccountLinker, verifier *accounts.TelegramInitDataVerifier) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+TelegramLinkPath, func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeError(w, accounts.ErrUnauthorized)
			return
		}
		initData, ok := readTelegramLinkInitData(w, r)
		if !ok {
			return
		}
		if err := linker.LinkTelegram(r.Context(), token, initData, verifier); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func readTelegramLinkInitData(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, telegramLinkBodyLimitBytes))
	if err != nil || !utf8.Valid(body) {
		invalid(w, "body")
		return "", false
	}
	// Read the sole key explicitly because a struct decoder accepts duplicates and case aliases.
	decoder := json.NewDecoder(bytes.NewReader(body))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return "", false
	}
	key, err := decoder.Token()
	if err == nil && key == json.Delim('}') && decoder.Decode(new(any)) == io.EOF {
		invalid(w, "init_data")
		return "", false
	}
	if err != nil || key != "init_data" {
		invalid(w, "body")
		return "", false
	}
	var value json.RawMessage
	if err := decoder.Decode(&value); err != nil {
		invalid(w, "body")
		return "", false
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return "", false
	}
	var initData string
	if err := json.Unmarshal(value, &initData); err != nil || strings.TrimSpace(initData) == "" {
		invalid(w, "init_data")
		return "", false
	}
	return initData, true
}
