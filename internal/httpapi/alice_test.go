package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/alice"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

type aliceOtherIssuer struct{}

func (aliceOtherIssuer) Verify(ctx context.Context, credential string) (accounts.Identity, error) {
	identity, err := (testIdentityProvider{}).Verify(ctx, credential)
	identity.Issuer = "https://other-identity.example.test"
	return identity, err
}

func TestAliceHandshakeAndConsent(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	ctx := t.Context()
	grants := alice.NewGrantStore(db)
	for range 2 {
		if err := grants.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	binding := alice.Binding{Issuer: "https://identity.example.test", ClientID: "alice-client", Resource: "https://voice.example.test/alice/webhook", SkillID: "test-skill"}
	scope := []string{alice.ScopeInvoke}
	proof := mcpauth.Principal{Issuer: binding.Issuer, Subject: "alice-owner", ClientID: binding.ClientID, Scopes: scope}
	foreignProof := proof
	foreignProof.Subject = "alice-peer"
	wrongClient := proof
	wrongClient.ClientID = "mcp-client"
	wrongIssuer := proof
	wrongIssuer.Issuer = "https://other-identity.example.test"
	wrongScope := proof
	wrongScope.Scopes = []string{mcpauth.ScopeRead}
	verifier := oauthReadTestVerifier{
		"owner-proof": proof, "peer-proof": foreignProof, "wrong-client": wrongClient, "wrong-issuer": wrongIssuer, "wrong-scope": wrongScope,
	}
	sessions := accounts.NewService(db, testIdentityProvider{}, "")
	app := NewHandler(store, sessions)
	handler := NewAliceHandler(sessions, verifier, grants, binding)
	login := func(handler http.Handler, subject string) accounts.IssuedSession {
		t.Helper()
		return decode[accounts.IssuedSession](t, exchange(t, handler, subject, challengeForTest(t, handler).Nonce), http.StatusCreated)
	}
	owner := login(app, proof.Subject)
	peer := login(app, foreignProof.Subject)
	otherIssuer := login(NewHandler(store, accounts.NewService(db, aliceOtherIssuer{}, "")), "other-issuer")
	if _, err := store.Create(ctx, owner.AccountID, "before-alice", nutrition.CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 42}); err != nil {
		t.Fatal(err)
	}
	before, err := store.Snapshot(ctx, owner.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	request := func(token, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := requestWithToken(handler, token, method, path, "", body)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("Alice response was cacheable")
		}
		return w
	}
	set := func(session, body string) *httptest.ResponseRecorder {
		return request(session, http.MethodPut, AliceGrantPath, body)
	}
	webhook := func(token, body string) *httptest.ResponseRecorder {
		return request(token, http.MethodPost, AliceWebhookPath, body)
	}
	const command = `"request":{"type":"SimpleUtterance","command":"private fixture utterance"},`
	const base = `"version":"1.0","session":{"skill_id":"test-skill","session_id":"test-session","message_id":0}`
	const canLink = `"meta":{"interfaces":{"account_linking":{}}},`
	body := "{" + command + base + "}"
	linkBody := "{" + canLink + base + "}"
	speech := func(token, body, want string) {
		t.Helper()
		result := decode[aliceWebhookResponse](t, webhook(token, body), http.StatusOK)
		if result.Version != "1.0" || result.StartAccountLinking != nil || result.Response == nil ||
			result.Response.Text != want || result.Response.EndSession {
			t.Fatal("unexpected Alice speech response")
		}
	}
	checkState := func(session string, desired bool, body string) {
		t.Helper()
		if result := decode[aliceGrantInput](t, set(session, body), http.StatusOK); result.Enabled != desired {
			t.Fatalf("consent receipt enabled=%t, want %t", result.Enabled, desired)
		}
	}
	expectStatus(t, requestWithToken(app, "", http.MethodPost, AliceWebhookPath, "", body), http.StatusNotFound)
	expectStatus(t, requestWithToken(app, owner.AccessToken, http.MethodPut, AliceGrantPath, "", `{"enabled":true}`), http.StatusNotFound)
	expectUnauthorized(t, set("", `{"enabled":true}`))
	expectUnauthorized(t, set("owner-proof", `{"enabled":true}`))
	if result := decode[apiError](t, set(otherIssuer.AccessToken, `{"enabled":true}`), http.StatusForbidden); result.Code != "access_denied" {
		t.Fatal("account without the configured issuer changed consent")
	}
	for _, bad := range []string{
		`{"enabled":true,"enabled":false}`, `{"enabled":true,"account_id":"other"}`, `{"Enabled":true}`, `{"enabled":null}`, `{"enabled":1}`, strings.Repeat(" ", 1024) + `{"enabled":true}`,
	} {
		if got := decode[apiError](t, set(owner.AccessToken, bad), http.StatusBadRequest); got.Code != "invalid_request" {
			t.Fatal("invalid grant request was not rejected safely")
		}
	}
	speech("owner-proof", body, aliceLinkDisabled)
	checkState(owner.AccessToken, true, `{"enabled":true}`)
	speech("owner-proof", body, aliceLinkConfirmed)
	speech("peer-proof", body, aliceLinkDisabled)
	for _, token := range []string{owner.AccessToken, "wrong-client", "wrong-scope", "wrong-issuer", ""} {
		speech(token, body, aliceLinkAuthorization)
		result := decode[aliceWebhookResponse](t, webhook(token, linkBody), http.StatusOK)
		if result.Version != "1.0" || result.StartAccountLinking == nil || result.Response != nil {
			t.Fatal("supported unauthorized surface did not get the authorization card alone")
		}
	}
	speech("", strings.Replace(body, `"message_id":0`, `"message_id":0,"user":{"access_token":"owner-proof"}`, 1), aliceLinkAuthorization)
	for _, bad := range []string{
		strings.Replace(body, `"1.0"`, `1.0`, 1),
		strings.Replace(body, "test-skill", "different-skill", 1),
		strings.Replace(body, "test-session", "bad session", 1),
		strings.Replace(body, `"message_id":0`, `"message_id":-1`, 1),
		strings.Replace(body, `"message_id":0`, `"message_id":1.0`, 1),
		strings.Replace(body, `"message_id":0`, `"message_id":null`, 1),
		strings.Replace(body, `"message_id":0`, `"message_id":100000000`, 1),
		strings.Replace(body, `"message_id":0`, `"message_id":0,"message_id":1`, 1),
		body + strings.Repeat(" ", aliceWebhookBodyLimit),
	} {
		if got := decode[apiError](t, webhook("owner-proof", bad), http.StatusBadRequest); got != (apiError{Code: "invalid_request", Field: "body"}) {
			t.Fatal("invalid webhook response leaked details")
		}
	}

	otherBinding := binding
	otherBinding.SkillID = "different-skill"
	if _, err := grants.Resolve(ctx, otherBinding, proof.Subject); !errors.Is(err, alice.ErrGrantDenied) {
		t.Fatalf("grant transferred to a different skill: %v", err)
	}
	otherBinding = binding
	otherBinding.ClientID = wrongClient.ClientID
	if _, err := grants.Resolve(ctx, otherBinding, proof.Subject); !errors.Is(err, alice.ErrGrantDenied) {
		t.Fatalf("grant transferred to a different OAuth client: %v", err)
	}
	checkState(peer.AccessToken, true, `{"enabled":true}`)
	checkState(owner.AccessToken, false, `{"enabled":false}`)
	speech("owner-proof", body, aliceLinkDisabled)
	speech("peer-proof", body, aliceLinkConfirmed)
	expectStatus(t, requestWithToken(app, owner.AccessToken, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, set(owner.AccessToken, `{"enabled":true}`))
	if after, err := store.Snapshot(ctx, owner.AccountID); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("handshake changed history: %v", err)
	}
	var rows int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM alice_grants`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("unexpected Alice consent rows=%d, error=%v", rows, err)
	}
}
