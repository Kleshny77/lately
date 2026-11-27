package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"lately/internal/accounts"
)

const telegramLinkTestToken = "1234:synthetic-http-link-fixture"

type telegramLinkerFunc func(context.Context, string, string, *accounts.TelegramInitDataVerifier) error

func (f telegramLinkerFunc) LinkTelegram(ctx context.Context, token, initData string, verifier *accounts.TelegramInitDataVerifier) error {
	return f(ctx, token, initData, verifier)
}

func TestTelegramLinkRemainsAbsentInDefaultHandler(t *testing.T) {
	handler := NewHandler(nil, testSessions{})
	response := request(handler, http.MethodPost, TelegramLinkPath, "", `{"init_data":"fixture"}`)
	expectStatus(t, response, http.StatusNotFound)
	expectTelegramLinkNoStore(t, response)
}

func TestTelegramLinkStrictInputAndNoStore(t *testing.T) {
	verifier, err := accounts.NewTelegramInitDataVerifier(telegramLinkTestToken)
	if err != nil {
		t.Fatal(err)
	}
	var called int
	const raw = "  query_id=kept%2b%26%3d&user=raw  "
	handler := NewTelegramLinkHandler(telegramLinkerFunc(func(
		_ context.Context, gotToken, gotRaw string, gotVerifier *accounts.TelegramInitDataVerifier,
	) error {
		called++
		if gotToken != token || gotRaw != raw || gotVerifier != verifier {
			t.Fatal("linker must receive the original string, bearer and configured verifier")
		}
		return nil
	}), verifier)
	validBody := telegramLinkTestBody(t, raw)

	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, TelegramLinkPath, "", validBody))
	duplicateBearer := httptest.NewRequest(http.MethodPost, TelegramLinkPath, strings.NewReader(validBody))
	duplicateBearer.Header.Add("Authorization", "Bearer "+token)
	duplicateBearer.Header.Add("Authorization", "Bearer another-token")
	duplicateResponse := httptest.NewRecorder()
	handler.ServeHTTP(duplicateResponse, duplicateBearer)
	expectUnauthorized(t, duplicateResponse)
	wrongMethod := request(handler, http.MethodGet, TelegramLinkPath, "", "")
	expectStatus(t, wrongMethod, http.StatusMethodNotAllowed)
	expectTelegramLinkNoStore(t, wrongMethod)

	for _, test := range []struct{ body, field string }{
		{"", "body"},
		{`null`, "body"},
		{`[]`, "body"},
		{`{"init_data":`, "body"},
		{`{"INIT_DATA":"fixture"}`, "body"},
		{`{"init_data":"fixture","account_id":"other"}`, "body"},
		{`{"init_data":"one","\u0069nit_data":"two"}`, "body"},
		{validBody + " {}", "body"},
		{"{\"init_data\":\"\xff\"}", "body"},
		{validBody + strings.Repeat(" ", telegramLinkBodyLimitBytes-len(validBody)+1), "body"},
		{`{}`, "init_data"},
		{`{"init_data":null}`, "init_data"},
		{`{"init_data":42}`, "init_data"},
		{`{"init_data":" \t"}`, "init_data"},
	} {
		response := request(handler, http.MethodPost, TelegramLinkPath, "", test.body)
		errBody := decode[apiError](t, response, http.StatusBadRequest)
		expectTelegramLinkNoStore(t, response)
		if errBody.Code != "invalid_request" || errBody.Field != test.field {
			t.Fatalf("got %+v, want invalid_request for %s", errBody, test.field)
		}
	}
	if called != 0 {
		t.Fatal("incorrect requests reached the link service")
	}

	atLimit := validBody + strings.Repeat(" ", telegramLinkBodyLimitBytes-len(validBody))
	expectTelegramLinkSuccess(t, request(handler, http.MethodPost, TelegramLinkPath, "", atLimit))
	if called != 1 {
		t.Fatalf("link service called %d times, want one", called)
	}
}

func TestTelegramLinkWithRealLatelySessions(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	sessions := accounts.NewService(pool, testIdentityProvider{}, "")
	verifier, err := accounts.NewTelegramInitDataVerifier(telegramLinkTestToken)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", NewHandler(store, sessions))
	mux.Handle(TelegramLinkPath, NewTelegramLinkHandler(sessions, verifier))
	first := decode[accounts.IssuedSession](t, exchange(t, mux, "telegram-owner", challengeForTest(t, mux).Nonce), http.StatusCreated)
	other := decode[accounts.IssuedSession](t, exchange(t, mux, "other-owner", challengeForTest(t, mux).Nonce), http.StatusCreated)

	ctx := t.Context()
	var now int64
	if err := pool.QueryRow(ctx, "SELECT floor(extract(epoch FROM clock_timestamp()))::bigint").Scan(&now); err != nil {
		t.Fatal(err)
	}
	link := func(token, raw string) *httptest.ResponseRecorder {
		return requestWithToken(mux, token, http.MethodPost, TelegramLinkPath, "", telegramLinkTestBody(t, raw))
	}
	raw := telegramLinkTestData(now, "linked fixture + &= ")
	expectUnauthorized(t, link("", raw))
	expectUnauthorized(t, link("wrong-session", raw))
	expectUnauthorized(t, link(first.AccessToken, telegramLinkTestData(now-301, "expired fixture")))
	expectUnauthorized(t, link(first.AccessToken, telegramLinkTestData(now, strings.Repeat("q", 16*1024))))
	expectUnauthorized(t, link(first.AccessToken, strings.Replace(raw, "4294967347", "4294967348", 1)))

	expectTelegramLinkSuccess(t, link(first.AccessToken, raw))
	expectUnauthorized(t, link(first.AccessToken, raw))
	fresh := telegramLinkTestData(now, "fresh launch from another owner")
	expectUnauthorized(t, link(other.AccessToken, fresh))
	expectTelegramLinkSuccess(t, link(first.AccessToken, fresh))

	var ownerID string
	if err := pool.QueryRow(ctx, `SELECT account_id FROM account_identities
		WHERE issuer='telegram-mini-app' AND subject='4294967347'`).Scan(&ownerID); err != nil || ownerID != first.AccountID {
		t.Fatalf("unexpected Telegram linkage (err=%v)", err)
	}
	var sessionCount, launchCount int
	err = pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM account_sessions), (SELECT count(*) FROM telegram_launches)").
		Scan(&sessionCount, &launchCount)
	if err != nil || sessionCount != 2 || launchCount != 2 {
		t.Fatalf("unexpected session/claim counts: %d/%d (err=%v)", sessionCount, launchCount, err)
	}

	pool.Close()
	response := link(first.AccessToken, telegramLinkTestData(now, "storage failure"))
	expectStatus(t, response, http.StatusInternalServerError)
	expectTelegramLinkNoStore(t, response)
	if response.Body.String() != "{\"code\":\"storage_error\"}\n" {
		t.Fatal("storage response must contain only the public error code")
	}
}

func expectTelegramLinkSuccess(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	expectStatus(t, response, http.StatusNoContent)
	expectTelegramLinkNoStore(t, response)
	if response.Body.Len() != 0 || response.Header().Get("Set-Cookie") != "" || response.Header().Get("Location") != "" {
		t.Fatal("successful Telegram link must be empty and issue no session or redirect")
	}
}

func expectTelegramLinkNoStore(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("Telegram link response must use Cache-Control: no-store")
	}
}

func telegramLinkTestBody(t *testing.T, initData string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"init_data": initData})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func telegramLinkTestData(authDate int64, queryID string) string {
	date := strconv.FormatInt(authDate, 10)
	const user = `{"id":4294967347,"first_name":"Fixture + &"}`
	params := url.Values{"auth_date": {date}, "query_id": {queryID}, "user": {user}}
	key := hmac.New(sha256.New, []byte("WebAppData"))
	key.Write([]byte(telegramLinkTestToken))
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write([]byte("auth_date=" + date + "\nquery_id=" + queryID + "\nuser=" + user))
	params.Set("hash", hex.EncodeToString(mac.Sum(nil)))
	return params.Encode()
}
