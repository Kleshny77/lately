package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/nutrition"
)

const (
	challengePath = "/v1/auth/challenges"
	loginPath     = "/v1/auth/sessions"
	logoutPath    = "/v1/auth/session"
)

type testSessions struct {
	account string
	err     error
}

func (s testSessions) Authenticate(_ context.Context, accessToken string) (string, error) {
	if accessToken != token {
		return "", accounts.ErrUnauthorized
	}
	return s.account, s.err
}

func (s testSessions) Challenge(context.Context) (accounts.LoginChallenge, error) {
	return accounts.LoginChallenge{}, s.err
}

func (s testSessions) Login(context.Context, string) (accounts.IssuedSession, error) {
	return accounts.IssuedSession{}, s.err
}

func (s testSessions) Revoke(context.Context, string) error { return s.err }

func expectUnauthorized(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	got := decode[apiError](t, response, http.StatusUnauthorized)
	if got.Code != "unauthorized" || response.Header().Get("WWW-Authenticate") != "Bearer" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected authorization error: %+v %v", got, response.Header())
	}
}

func TestAuthInputAndStorageErrors(t *testing.T) {
	handler := NewHandler(nil, testSessions{err: errors.New("internal database details")})
	for _, invalidRequest := range []struct {
		path  string
		body  string
		field string
	}{
		{challengePath, `{}`, "body"},
		{loginPath, "", "body"},
		{loginPath, `{}`, "credential"},
		{loginPath, `{"credential":" "}`, "credential"},
		{loginPath, `{"credential":42}`, "body"},
		{loginPath, `{"credential":"test","account_id":"other"}`, "body"},
		{loginPath, `{"credential":"test"} {}`, "body"},
		{loginPath, `{"credential":"` + strings.Repeat("x", maxLoginBodyBytes) + `"}`, "body"},
	} {
		response := requestWithToken(handler, "", http.MethodPost, invalidRequest.path, "", invalidRequest.body)
		body := decode[apiError](t, response, http.StatusBadRequest)
		if body.Code != "invalid_request" || body.Field != invalidRequest.field {
			t.Fatalf("invalid request: got %+v, want invalid_request for %s", body, invalidRequest.field)
		}
	}

	duplicate := httptest.NewRequest(http.MethodGet, date, nil)
	duplicate.Header.Add("Authorization", "Bearer "+token)
	duplicate.Header.Add("Authorization", "Bearer other")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, duplicate)
	expectUnauthorized(t, response)
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodDelete, logoutPath, "", ""))

	for _, response := range []*httptest.ResponseRecorder{
		requestWithToken(handler, "", http.MethodPost, challengePath, "", ""),
		requestWithToken(handler, "", http.MethodPost, loginPath, "", `{"credential":"test"}`),
		request(handler, http.MethodGet, date, "", ""),
		request(handler, http.MethodDelete, logoutPath, "", ""),
	} {
		got := decode[apiError](t, response, http.StatusInternalServerError)
		if got.Code != "storage_error" || strings.Contains(response.Body.String(), "internal database details") || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected storage error: %+v %v", got, response.Header())
		}
	}
}

type testIdentityProvider struct{}

func (testIdentityProvider) Verify(_ context.Context, credential string) (accounts.Identity, error) {
	assertion, validPrefix := strings.CutPrefix(credential, "verified/")
	subject, nonce, validClaims := strings.Cut(assertion, "/")
	if !validPrefix || !validClaims || subject == "" || nonce == "" {
		return accounts.Identity{}, accounts.ErrUnauthorized
	}
	return accounts.Identity{Issuer: "https://identity.example.test", Subject: subject, Nonce: nonce}, nil
}

func challengeForTest(t *testing.T, handler http.Handler) accounts.LoginChallenge {
	t.Helper()
	response := requestWithToken(handler, "", http.MethodPost, challengePath, "", "")
	challenge := decode[accounts.LoginChallenge](t, response, http.StatusCreated)
	if challenge.Nonce == "" || challenge.ExpiresAt.IsZero() || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected challenge: %+v %v", challenge, response.Header())
	}
	return challenge
}

func exchange(t *testing.T, handler http.Handler, subject, nonce string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"credential":%q}`, "verified/"+subject+"/"+nonce)
	return requestWithToken(handler, "", http.MethodPost, loginPath, "", body)
}

func TestAccountSessionLifecycle(t *testing.T) {
	config := testDatabase(t)
	store, db := openStore(t, config)
	handler := NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	firstNonce := challengeForTest(t, handler).Nonce
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, loginPath, "", `{"credential":"invalid assertion"}`))
	firstResponse := exchange(t, handler, "owner", firstNonce)
	first := decode[accounts.IssuedSession](t, firstResponse, http.StatusCreated)
	if first.AccessToken == "" || first.AccountID == "" || first.ExpiresAt.IsZero() || firstResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected session: %+v %v", first, firstResponse.Header())
	}
	expectUnauthorized(t, exchange(t, handler, "owner", firstNonce))
	second := decode[accounts.IssuedSession](t, exchange(t, handler, "owner", challengeForTest(t, handler).Nonce), http.StatusCreated)
	other := decode[accounts.IssuedSession](t, exchange(t, handler, "other", challengeForTest(t, handler).Nonce), http.StatusCreated)
	if first.AccessToken == second.AccessToken || first.AccountID != second.AccountID || first.AccountID == other.AccountID {
		t.Fatal("sessions do not preserve account identity and isolation")
	}
	created := requestWithToken(handler, first.AccessToken, http.MethodPost, "/v1/meals", "owner-create", create)
	meal := decode[nutrition.Meal](t, created, http.StatusCreated)
	path := "/v1/meals/" + meal.ID

	db.Close()
	store, db = openStore(t, config)
	handler = NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	seen := decode[nutrition.Meal](t, requestWithToken(handler, second.AccessToken, http.MethodGet, path, "", ""), http.StatusOK)
	if seen.ID != meal.ID || seen.Grams != 56 {
		t.Fatalf("second session did not see saved meal after restart: %+v", seen)
	}
	for _, suffix := range []string{"", "/revisions"} {
		expectStatus(t, requestWithToken(handler, other.AccessToken, http.MethodGet, path+suffix, "", ""), http.StatusNotFound)
	}
	expectStatus(t, requestWithToken(handler, other.AccessToken, http.MethodPatch, path+"/portion", "other-edit", `{"grams":28,"revision":1}`), http.StatusNotFound)
	summary := decode[nutrition.Summary](t, requestWithToken(handler, other.AccessToken, http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 0 || summary.KnownProtein != nil {
		t.Fatalf("unrelated account saw the meal: %+v", summary)
	}

	logout := requestWithToken(handler, first.AccessToken, http.MethodDelete, logoutPath, "", "")
	expectStatus(t, logout, http.StatusNoContent)
	if logout.Body.Len() != 0 || logout.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected logout response")
	}
	expectUnauthorized(t, requestWithToken(handler, first.AccessToken, http.MethodGet, path, "", ""))
	expectUnauthorized(t, requestWithToken(handler, first.AccessToken, http.MethodDelete, logoutPath, "", ""))
	expectStatus(t, requestWithToken(handler, second.AccessToken, http.MethodGet, path, "", ""), http.StatusOK)
}

func TestExpiredLoginChallengeAndSession(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	handler := NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	challenge := challengeForTest(t, handler)
	nonceHash := sha256.Sum256([]byte(challenge.Nonce))
	result, err := db.Exec(t.Context(), `UPDATE login_challenges SET expires_at = now() - interval '1 minute' WHERE nonce_hash = $1`, nonceHash[:])
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("expire challenge: %s, %v", result, err)
	}
	expectUnauthorized(t, exchange(t, handler, "owner", challenge.Nonce))
	expectUnauthorized(t, exchange(t, handler, "owner", "unrecognized-nonce"))

	session := decode[accounts.IssuedSession](t, exchange(t, handler, "owner", challengeForTest(t, handler).Nonce), http.StatusCreated)
	tokenHash := sha256.Sum256([]byte(session.AccessToken))
	result, err = db.Exec(t.Context(), `UPDATE account_sessions SET issued_at = now() - interval '2 minutes',
		expires_at = now() - interval '1 minute' WHERE token_hash = $1`, tokenHash[:])
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("expire session: %s, %v", result, err)
	}
	expectUnauthorized(t, requestWithToken(handler, session.AccessToken, http.MethodGet, date, "", ""))
	expectUnauthorized(t, requestWithToken(handler, session.AccessToken, http.MethodDelete, logoutPath, "", ""))
}

func TestSessionsAreBoundToAuthenticationMode(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	const developmentAccount = "local-development"
	if err := store.EnsureAccount(t.Context(), developmentAccount); err != nil {
		t.Fatal(err)
	}
	dev, err := accounts.NewDevVerifier(token)
	if err != nil {
		t.Fatal(err)
	}
	development := NewHandler(store, accounts.NewService(db, dev, developmentAccount))
	oidc := NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	devSession := decode[accounts.IssuedSession](t, requestWithToken(development, "", http.MethodPost, loginPath,
		"", fmt.Sprintf(`{"credential":%q}`, token)), http.StatusCreated)
	oidcSession := decode[accounts.IssuedSession](t, exchange(t, oidc, "owner", challengeForTest(t, oidc).Nonce), http.StatusCreated)

	expectUnauthorized(t, requestWithToken(development, token, http.MethodGet, date, "", ""))
	expectUnauthorized(t, requestWithToken(oidc, devSession.AccessToken, http.MethodGet, date, "", ""))
	expectUnauthorized(t, requestWithToken(oidc, devSession.AccessToken, http.MethodDelete, logoutPath, "", ""))
	expectUnauthorized(t, requestWithToken(development, oidcSession.AccessToken, http.MethodGet, date, "", ""))
	expectUnauthorized(t, requestWithToken(development, oidcSession.AccessToken, http.MethodDelete, logoutPath, "", ""))
	expectStatus(t, requestWithToken(development, devSession.AccessToken, http.MethodGet, date, "", ""), http.StatusOK)
	expectStatus(t, requestWithToken(oidc, oidcSession.AccessToken, http.MethodGet, date, "", ""), http.StatusOK)
}

func TestConcurrentLoginChallenges(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	handler := NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	first := challengeForTest(t, handler).Nonce
	second := challengeForTest(t, handler).Nonce
	responses := make(chan *httptest.ResponseRecorder, 3)
	for _, nonce := range []string{first, first, second} {
		go func() { responses <- exchange(t, handler, "owner", nonce) }()
	}
	var accepted []accounts.IssuedSession
	for range 3 {
		response := <-responses
		if response.Code == http.StatusUnauthorized {
			expectUnauthorized(t, response)
			continue
		}
		accepted = append(accepted, decode[accounts.IssuedSession](t, response, http.StatusCreated))
	}
	if len(accepted) != 2 || accepted[0].AccountID != accepted[1].AccountID || accepted[0].AccessToken == accepted[1].AccessToken {
		t.Fatal("two distinct challenges must create separate sessions for the same account")
	}
}
