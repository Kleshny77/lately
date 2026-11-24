package httpapi

import (
	"io"
	"net/http"
	"strings"

	"lately/internal/accounts"
)

const maxLoginBodyBytes = 16 << 10

func (a api) challenge(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if len(body) != 0 || err != nil {
			invalid(w, "body")
			return
		}
	}
	challenge, err := a.sessions.Challenge(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, challenge)
}

func (a api) login(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Credential string `json:"credential"`
	}
	if !readJSON(w, r, &input, maxLoginBodyBytes) {
		return
	}
	if strings.TrimSpace(input.Credential) == "" {
		invalid(w, "credential")
		return
	}
	session, err := a.sessions.Login(r.Context(), input.Credential)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, session)
}

func (a api) logout(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		writeError(w, accounts.ErrUnauthorized)
		return
	}
	if err := a.sessions.Revoke(r.Context(), token); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a api) withSession(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeError(w, accounts.ErrUnauthorized)
			return
		}
		account, err := a.sessions.Authenticate(r.Context(), token)
		if err != nil {
			writeError(w, err)
			return
		}
		next(w, r, account)
	}
}

func bearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, separated := strings.Cut(values[0], " ")
	token = strings.TrimLeft(token, " ")
	if !separated || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t\r\n,") {
		return "", false
	}
	return token, true
}
