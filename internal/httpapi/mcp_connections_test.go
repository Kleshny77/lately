package httpapi

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/diary"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestMCPConnectionManagement(t *testing.T) {
	nutritionStore, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		clientA = "client-a"
		clientB = "client+b/%2F"
		subject = "connection-owner"
		foreign = "another-owner"
		day     = "2026-12-01"
		scopes  = `{"scopes":["meals:read"]}`
		events  = `{"access":"events"}`
		off     = `{"access":"off"}`
	)
	issuer, sign := connectionTestIssuer(t)
	verifier, err := mcpauth.NewVerifierForClients(ctx, issuer.URL, diaryMCPResource, []string{clientA, clientB}, issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	legacyVerifier, err := mcpauth.NewVerifier(ctx, issuer.URL, diaryMCPResource, clientA, issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	tokenA, tokenB := sign(clientA, subject), sign(clientB, subject)
	unknownToken, foreignToken := sign("unregistered", subject), sign(clientB, foreign)
	bindingA := mcpauth.GrantBinding{Issuer: issuer.URL, Resource: diaryMCPResource, Subject: subject, ClientID: clientA}
	bindingB := bindingA
	bindingB.ClientID = clientB
	grants := mcpauth.NewGrantStore(pool)
	diaryStore := diary.NewStore(pool)
	if err := diaryStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	newMCPHandler := func(verifier *mcpauth.Verifier) http.Handler {
		t.Helper()
		handler, err := NewOAuthMCPHandlerWithDiary(nutritionStore, diaryStore, diaryMCPResource, issuer.URL, verifier, grants)
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}
	mcpHandler, legacyMCPHandler := newMCPHandler(verifier), newMCPHandler(legacyVerifier)

	sessions := accounts.NewService(pool, testIdentityProvider{}, "")
	management := NewMCPConnectionManagementHandler(sessions, map[string]mcpauth.GrantBinding{clientA: bindingA, clientB: bindingB}, grants)
	mux := http.NewServeMux()
	mux.Handle("/", NewHandler(nutritionStore, sessions))
	mux.Handle(MCPGrantPath, NewMCPGrantManagementHandler(sessions, bindingA, grants))
	mux.Handle(MCPDiaryGrantPath, NewMCPDiaryGrantManagementHandler(sessions, bindingA, grants))
	mux.Handle(MCPConnectionsPath, NewMCPConnectionsHandler(sessions, issuer.URL, subject, []string{clientA, clientB}, grants))
	mux.Handle(MCPConnectionGrantPath, management)
	mux.Handle(MCPConnectionDiaryGrantPath, management)
	login := func(subject string) accounts.IssuedSession {
		t.Helper()
		return decode[accounts.IssuedSession](t, exchange(t, mux, subject, challengeForTest(t, mux).Nonce), http.StatusCreated)
	}
	owner, other := login(subject), login(foreign)
	catalog := func(token, query, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := requestWithToken(mux, token, http.MethodGet, MCPConnectionsPath+query, "", body)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("connection catalog response lacks no-store")
		}
		return response
	}
	expectStatus(t, catalog(owner.AccessToken, "", ""), http.StatusForbidden)
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3), ($1, $4, $5)`, issuer.URL, subject, owner.AccountID, foreign, other.AccountID); err != nil {
		t.Fatal(err)
	}
	meal, err := nutritionStore.Create(ctx, owner.AccountID, "meal-for-connections", nutrition.CreateMeal{Name: "Тестовый приём", Date: day, Grams: 42})
	if err != nil {
		t.Fatal(err)
	}
	entry := diary.Entry{ID: "00000000-0000-4000-8000-000000000001", Date: day, Events: []string{"Тестовое событие"}}
	recordDiaryFixture(t, diaryStore, owner.AccountID, entry)

	grantB := MCPConnectionGrantPath + "?client_id=" + url.QueryEscape(clientB)
	diaryB := MCPConnectionDiaryGrantPath + "?client_id=" + url.QueryEscape(clientB)
	diaryA := MCPConnectionDiaryGrantPath + "?client_id=" + clientA
	manage := func(session, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := requestWithToken(mux, session, method, path, "", body)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("management response lacks no-store")
		}
		return response
	}
	expectAccess := func(path string, want mcpauth.DiaryAccess) {
		t.Helper()
		got := decode[mcpDiaryGrantAccess](t, manage(owner.AccessToken, http.MethodGet, path, ""), http.StatusOK)
		if got.Access != want {
			t.Fatalf("diary access at %s: got %q, want %q", path, got.Access, want)
		}
	}
	deny := func(response *httptest.ResponseRecorder) {
		t.Helper()
		if got := decode[apiError](t, response, http.StatusForbidden); got != (apiError{Code: "access_denied"}) {
			t.Fatalf("unexpected denial: %+v", got)
		}
	}
	expectCatalog := func() {
		t.Helper()
		const want = `{"connections":[{"client_id":"` + clientA + `"},{"client_id":"` + clientB + `"}]}`
		response := catalog(owner.AccessToken, "", "")
		expectStatus(t, response, http.StatusOK)
		if got := strings.TrimSpace(response.Body.String()); got != want {
			t.Fatalf("connection catalog: got %s, want %s", got, want)
		}
	}
	call := func(handler http.Handler, token, tool string, arguments any) diaryMCPReply {
		t.Helper()
		response := diaryMCPRequest(t, handler, token, "tools/call", map[string]any{"name": tool, "arguments": arguments})
		return decode[diaryMCPReply](t, response, http.StatusOK)
	}
	expectDiary := func(token string, enabled bool) {
		t.Helper()
		reply := call(mcpHandler, token, diaryDayToolName, map[string]string{"date": day})
		if !enabled {
			if reply.Error == nil || reply.Error.Code != -32602 || reply.Result != nil {
				t.Fatal("token can call the disabled diary tool")
			}
			return
		}
		var result mcp.CallToolResult
		if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil {
			t.Fatalf("expected diary result: %+v", reply)
		}
		expectMCPDiaryPage(t, result, mcpDiaryDay{
			Date: day, Entries: []mcpDiaryDayEntry{{ID: entry.ID, Events: entry.Events}},
		})
	}
	expectMeal := func(handler http.Handler, token string) {
		t.Helper()
		reply := call(handler, token, "get_meal", map[string]string{"meal_id": meal.ID})
		var result struct {
			IsError bool           `json:"isError"`
			Meal    nutrition.Meal `json:"structuredContent"`
		}
		if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil || result.IsError || result.Meal.ID != meal.ID {
			t.Fatalf("get_meal did not return the owner's meal: %+v", reply)
		}
	}

	expectCatalog()
	deny(catalog(other.AccessToken, "", ""))
	expectUnauthorized(t, catalog("", "", ""))
	expectUnauthorized(t, catalog(tokenB, "", ""))
	expectStatus(t, catalog(owner.AccessToken, "?client_id=client-a", ""), http.StatusBadRequest)
	expectStatus(t, catalog(owner.AccessToken, "", "{}"), http.StatusBadRequest)

	for _, path := range []string{
		MCPConnectionGrantPath,
		MCPConnectionGrantPath + "?client_id=",
		MCPConnectionGrantPath + "?client_id=%ZZ",
		MCPConnectionGrantPath + "?client_id=client-a&client_id=client-a",
		MCPConnectionGrantPath + "?client_id=client-a&subject=someone-else",
	} {
		response := manage(owner.AccessToken, http.MethodPut, path, scopes)
		if got := decode[apiError](t, response, http.StatusBadRequest); got != (apiError{Code: "invalid_request", Field: "query"}) {
			t.Fatalf("unexpected validation for %s: %+v", path, got)
		}
	}
	deny(manage(owner.AccessToken, http.MethodPut, MCPConnectionGrantPath+"?client_id=unregistered", scopes))
	deny(manage(other.AccessToken, http.MethodPut, grantB, scopes))
	expectUnauthorized(t, manage("", http.MethodPut, grantB, scopes))
	expectUnauthorized(t, manage(tokenB, http.MethodPut, grantB, scopes))
	deny(diaryMCPRequest(t, mcpHandler, tokenB, "tools/list", nil))
	expectStatus(t, diaryMCPRequest(t, mcpHandler, unknownToken, "tools/list", nil), http.StatusUnauthorized)
	expectStatus(t, manage(owner.AccessToken, http.MethodPut, MCPGrantPath, scopes), http.StatusOK)
	expectStatus(t, manage(owner.AccessToken, http.MethodPut, grantB, scopes), http.StatusOK)
	deny(manage(other.AccessToken, http.MethodDelete, grantB, ""))
	deny(manage(other.AccessToken, http.MethodGet, diaryB, ""))
	deny(manage(other.AccessToken, http.MethodPut, diaryB, events))
	deny(diaryMCPRequest(t, mcpHandler, foreignToken, "tools/list", nil))
	expectStatus(t, manage(owner.AccessToken, http.MethodPut, MCPDiaryGrantPath, events), http.StatusOK)
	expectAccess(diaryA, mcpauth.DiaryAccessEvents)
	expectAccess(diaryB, mcpauth.DiaryAccessOff)
	expectDiary(tokenA, true)
	expectDiary(tokenB, false)

	expectStatus(t, manage(owner.AccessToken, http.MethodPut, diaryB, events), http.StatusOK)
	expectStatus(t, manage(owner.AccessToken, http.MethodPut, diaryA, off), http.StatusOK)
	expectAccess(MCPDiaryGrantPath, mcpauth.DiaryAccessOff)
	expectAccess(diaryB, mcpauth.DiaryAccessEvents)
	expectDiary(tokenA, false)
	expectDiary(tokenB, true)
	expectMeal(mcpHandler, tokenA)
	expectMeal(mcpHandler, tokenB)
	expectMeal(legacyMCPHandler, tokenA)
	expectStatus(t, diaryMCPRequest(t, legacyMCPHandler, tokenB, "tools/list", nil), http.StatusUnauthorized)

	expectStatus(t, manage(owner.AccessToken, http.MethodDelete, grantB, ""), http.StatusNoContent)
	expectStatus(t, manage(owner.AccessToken, http.MethodDelete, grantB, ""), http.StatusNoContent)
	deny(manage(owner.AccessToken, http.MethodPut, grantB, scopes))
	deny(manage(owner.AccessToken, http.MethodGet, diaryB, ""))
	deny(manage(owner.AccessToken, http.MethodPut, diaryB, events))
	expectStatus(t, diaryMCPRequest(t, mcpHandler, tokenB, "tools/list", nil), http.StatusUnauthorized)
	expectAccess(diaryA, mcpauth.DiaryAccessOff)
	expectMeal(mcpHandler, tokenA)
	expectCatalog()
	if err := sessions.Revoke(ctx, owner.AccessToken); err != nil {
		t.Fatal(err)
	}
	expectUnauthorized(t, catalog(owner.AccessToken, "", ""))
}

func connectionTestIssuer(t *testing.T) (*httptest.Server, func(clientID, subject string) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		issuer := "https://" + r.Host
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer, "jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kid": "test-key", "kty": "RSA", "alg": "RS256", "use": "sig",
				"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, func(clientID, subject string) string {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"iss": server.URL, "sub": subject, "azp": clientID, "aud": diaryMCPResource,
			"typ": "Bearer", "exp": time.Now().Add(5 * time.Minute).Unix(),
			"scope": strings.Join([]string{mcpauth.ScopeRead, mcpauth.ScopeDiaryRead}, " "),
		})
		if err != nil {
			t.Fatal(err)
		}
		unsigned := encode([]byte(`{"alg":"RS256","kid":"test-key","typ":"JWT"}`)) + "." + encode(payload)
		digest := sha256.Sum256([]byte(unsigned))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + encode(signature)
	}
}
