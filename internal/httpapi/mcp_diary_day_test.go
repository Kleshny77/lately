package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/diary"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

const (
	diaryMCPResource = "https://mcp.example.test/mcp"
	diaryMCPIssuer   = "https://auth.example.test/realms/pilot"
)

type diaryMCPReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

func diaryMCPRequest(t *testing.T, handler http.Handler, token, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, diaryMCPResource, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	directives := strings.Split(recorder.Header().Get("Cache-Control"), ",")
	if !slices.ContainsFunc(directives, func(directive string) bool { return strings.TrimSpace(directive) == "no-store" }) {
		t.Fatal("missing no-store")
	}
	return recorder
}

func TestOAuthMCPDiaryDay(t *testing.T) {
	nutritionStore, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const (
		foreignAccount = "other-account"
		day            = "2026-11-24"
		nextDay        = "2026-11-25"
		largeDay       = "2026-11-26"
		emptyDay       = "2026-11-27"
		id1            = "00000000-0000-4000-8000-000000000001"
		id2            = "00000000-0000-4000-8000-000000000002"
		id3            = "00000000-0000-4000-8000-000000000003"
		id4            = "00000000-0000-4000-8000-000000000004"
		id5            = "00000000-0000-4000-8000-000000000005"
		raw            = " Тестовая расшифровка.\n<&\"\t"
	)
	first := diary.Entry{ID: id1, Date: day, Transcript: raw, Events: []string{"событие", "событие"}}
	second := diary.Entry{ID: id2, Date: day}
	anotherDay := diary.Entry{ID: id3, Date: nextDay, Transcript: "Соседний день", Events: []string{"другое событие"}}
	foreign := diary.Entry{ID: id1, Date: day, Transcript: "Другой владелец", Events: []string{"чужое событие"}}
	largeEvent := strings.Repeat("x", 70<<10)
	for _, entry := range []diary.Entry{second, first, anotherDay,
		{ID: id4, Date: largeDay, Transcript: "", Events: []string{largeEvent}},
		{ID: id5, Date: largeDay, Transcript: "", Events: []string{largeEvent}},
	} {
		recordDiaryFixture(t, store, owner, entry)
	}
	recordDiaryFixture(t, store, foreignAccount, foreign)
	meal, err := nutritionStore.Create(ctx, owner, "before-diary-mcp", nutrition.CreateMeal{Name: "Test meal", Date: day, Grams: 42})
	if err != nil {
		t.Fatal(err)
	}
	firstBinding := mcpauth.GrantBinding{Issuer: diaryMCPIssuer, Subject: "owner-subject", ClientID: "owner-client", Resource: diaryMCPResource}
	siblingBinding := firstBinding
	siblingBinding.ClientID = "sibling-client"
	foreignBinding := firstBinding
	foreignBinding.ClientID, foreignBinding.Subject = "foreign-client", "foreign-subject"
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3), ($1, $4, $5)`, diaryMCPIssuer, firstBinding.Subject, owner, foreignBinding.Subject, foreignAccount); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	for _, item := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{owner, firstBinding}, {owner, siblingBinding}, {foreignAccount, foreignBinding}} {
		if _, err := grants.Set(ctx, item.account, item.binding, []string{mcpauth.ScopeRead}); err != nil {
			t.Fatal(err)
		}
	}
	if err := grants.SetDiaryAccess(ctx, foreignAccount, foreignBinding, mcpauth.DiaryAccessTranscript); err != nil {
		t.Fatal(err)
	}
	principal := func(binding mcpauth.GrantBinding, scopes ...string) mcpauth.Principal {
		return mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
	}
	verifier := oauthReadTestVerifier{
		"both":            principal(firstBinding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead),
		"events":          principal(firstBinding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead),
		"diary-only":      principal(firstBinding, mcpauth.ScopeDiaryRead),
		"transcript-only": principal(firstBinding, mcpauth.ScopeRead, mcpauth.ScopeDiaryTranscriptRead),
		"meal":            principal(firstBinding, mcpauth.ScopeRead),
		"sibling":         principal(siblingBinding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead),
		"foreign":         principal(foreignBinding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead),
	}
	handler, err := NewOAuthMCPHandlerWithDiary(nutritionStore, store, diaryMCPResource, diaryMCPIssuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}

	verifyDiscovery := func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://mcp.example.test"+MCPOAuthMetadataPath, nil))
		meta := decode[protectedResourceMetadata](t, w, http.StatusOK)
		want := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite, mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead}
		if !slices.Equal(meta.ScopesSupported, want) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected discovery response: %s", w.Body)
		}
	}
	verifyDiscovery()
	rpc := func(token, method string, params any) diaryMCPReply {
		return decode[diaryMCPReply](t, diaryMCPRequest(t, handler, token, method, params), http.StatusOK)
	}
	checkTools := func(token string, want ...string) {
		t.Helper()
		reply := rpc(token, "tools/list", nil)
		var tools mcp.ListToolsResult
		if err := json.Unmarshal(reply.Result, &tools); err != nil || len(tools.Tools) != len(want) {
			t.Fatalf("unexpected tool list for %s: %s (%v)", token, reply.Result, err)
		}
		for _, tool := range tools.Tools {
			if !slices.Contains(want, tool.Name) || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatalf("unexpected tool: %+v", tool)
			}
		}
	}
	call := func(token, name string, args any) diaryMCPReply {
		return rpc(token, "tools/call", map[string]any{"name": name, "arguments": args})
	}
	callDay := func(token string, args any) mcp.CallToolResult {
		t.Helper()
		reply := call(token, diaryDayToolName, args)
		var result mcp.CallToolResult
		if err := json.Unmarshal(reply.Result, &result); err != nil {
			t.Fatalf("could not decode tool result (%v)", err)
		}
		return result
	}
	args := map[string]any{"date": day}
	checkUnavailable := func(token string) {
		t.Helper()
		checkTools(token, "get_meal", dailyProteinChangeTool, listMealsForDateTool, wakeFoodDayToolName)
		reply := call(token, diaryDayToolName, args)
		if reply.Error == nil || reply.Error.Code != -32602 || reply.Result != nil {
			t.Fatalf("token %s can call an unavailable diary tool", token)
		}
	}
	setLevel := func(level mcpauth.DiaryAccess) {
		t.Helper()
		if err := grants.SetDiaryAccess(ctx, owner, firstBinding, level); err != nil {
			t.Fatal(err)
		}
	}
	checkUnavailable("both")
	setLevel(mcpauth.DiaryAccessEvents)
	checkTools("both", diaryDayToolName, "get_meal", dailyProteinChangeTool, listMealsForDateTool, wakeFoodDayToolName)
	checkTools("diary-only", diaryDayToolName)
	checkUnavailable("meal")
	checkUnavailable("transcript-only")
	checkUnavailable("sibling")

	const credential = "synthetic-diary-mcp-fixture"
	const clarification = "  Подтверждённое уточнение.\n "
	sessionVerifier, err := accounts.NewDevVerifier(credential)
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, sessionVerifier, owner)
	session, err := sessions.Login(ctx, credential)
	if err != nil {
		t.Fatal(err)
	}
	rest := NewHandlerWithDiary(nutritionStore, sessions, nil, store)
	expectUnauthorized(t, requestWithToken(rest, "both", http.MethodPut, diaryEntryPath(day, first.ID), "",
		diaryEntryBody(t, first.Transcript, first.Events)))
	path := diaryClarificationPath(day, first.ID, firstClarificationID)
	body := clarificationBody(t, clarification)
	expectUnauthorized(t, requestWithToken(rest, "both", http.MethodPut, path, "", body))
	expectDiaryClarificationAccepted(t, requestWithToken(rest, session.AccessToken, http.MethodPut, path, "", body), http.StatusCreated)

	eventsWithClarification := append(slices.Clone(first.Events), clarification)
	firstPage := mcpDiaryDay{Date: day, Entries: []mcpDiaryDayEntry{{ID: first.ID, Events: eventsWithClarification}}, NextAfter: new(first.ID)}
	expectMCPDiaryPage(t, callDay("both", map[string]any{"date": day, "limit": 1}), firstPage)
	secondPage := mcpDiaryDay{Date: day, Entries: []mcpDiaryDayEntry{{ID: second.ID, Events: []string{}}}}
	expectMCPDiaryPage(t, callDay("both", map[string]any{"date": day, "limit": 1, "after": first.ID}), secondPage)
	expectMCPDiaryPage(t, callDay("both", map[string]any{"date": nextDay}), mcpDiaryDay{
		Date: nextDay, Entries: []mcpDiaryDayEntry{{ID: anotherDay.ID, Events: anotherDay.Events}},
	})
	expectMCPDiaryPage(t, callDay("both", map[string]any{"date": emptyDay}), mcpDiaryDay{Date: emptyDay, Entries: []mcpDiaryDayEntry{}})

	setLevel(mcpauth.DiaryAccessTranscript)
	expectMCPDiaryPage(t, callDay("both", args), mcpDiaryDay{Date: day, Entries: []mcpDiaryDayEntry{
		{ID: first.ID, Events: eventsWithClarification, Transcript: new(raw)},
		{ID: second.ID, Events: []string{}, Transcript: new(second.Transcript)},
	}})
	unredacted := mcpDiaryDay{Date: day, Entries: []mcpDiaryDayEntry{{ID: foreign.ID, Events: foreign.Events, Transcript: new(foreign.Transcript)}}}
	expectMCPDiaryPage(t, callDay("foreign", args), unredacted)
	expectMCPDiaryPage(t, callDay("events", map[string]any{"date": day, "limit": 1}), firstPage)
	checkUnavailable("transcript-only")
	for _, test := range []struct {
		args  string
		field string
	}{
		{`{}`, "date"},
		{`{"date":"2026-02-29"}`, "date"},
		{`{"date":"2026-11-24","after":"bad-cursor"}`, "after"},
		{`{"date":"2026-11-24","after":null}`, "after"},
		{`{"date":"2026-11-24","limit":0}`, "limit"},
		{`{"date":"2026-11-24","limit":101}`, "limit"},
		{`{"date":"2026-11-24","limit":1.5}`, "limit"},
		{`{"date":"2026-11-24","limit":null}`, "limit"},
		{`{"date":"2026-11-24","account_id":"private-fixture"}`, "arguments"},
		{`{"date":"2026-11-24","date":"2026-11-25"}`, "arguments"},
	} {
		result := callDay("both", json.RawMessage(test.args))
		expectMCPToolError(t, &result, apiError{Code: "invalid_request", Field: test.field})
	}
	large := callDay("events", map[string]any{"date": largeDay})
	if !large.IsError || large.StructuredContent != nil || len(large.Content) != 1 {
		t.Fatal("oversized result unexpectedly contained records")
	}
	detail, ok := large.Content[0].(*mcp.TextContent)
	if !ok || len(detail.Text) > 200 || !strings.Contains(detail.Text, `"result_too_large"`) || !strings.Contains(detail.Text, "Reduce limit") {
		t.Fatal("oversized error lacks a safe instruction to reduce the page size")
	}
	small := call("events", diaryDayToolName, map[string]any{"date": largeDay, "limit": 1})
	if len(small.Result) > maxMCPDiaryResultBytes {
		t.Fatal("successful on-wire result exceeds 256 KiB")
	}
	var single mcp.CallToolResult
	if err := json.Unmarshal(small.Result, &single); err != nil {
		t.Fatal(err)
	}
	expectMCPDiaryPage(t, single, mcpDiaryDay{
		Date: largeDay, Entries: []mcpDiaryDayEntry{{ID: id4, Events: []string{largeEvent}}}, NextAfter: new(id4),
	})

	setLevel(mcpauth.DiaryAccessEvents)
	expectMCPDiaryPage(t, callDay("both", map[string]any{"date": day, "limit": 1}), firstPage)
	setLevel(mcpauth.DiaryAccessOff)
	checkUnavailable("both")
	mealReply := call("both", "get_meal", map[string]any{"meal_id": meal.ID})
	var mealResult mcp.CallToolResult
	if err := json.Unmarshal(mealReply.Result, &mealResult); err != nil || mealResult.IsError || mealResult.StructuredContent == nil {
		t.Fatal("diary access change blocked meal reading")
	}
	if err := grants.Revoke(ctx, owner, firstBinding); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"tools/call", "tools/list"} {
		params := map[string]any{"name": diaryDayToolName, "arguments": args}
		response := diaryMCPRequest(t, handler, "both", method, params)
		if got := decode[apiError](t, response, http.StatusUnauthorized); got.Code != "invalid_token" {
			t.Fatalf("unexpected revoked response: %+v", got)
		}
	}
	if _, err := pool.Exec(ctx, "ALTER TABLE diary_entries RENAME TO test_unavailable_diary_entries"); err != nil {
		t.Fatal(err)
	}
	result := callDay("foreign", args)
	expectMCPToolError(t, &result, apiError{Code: "storage_error"})
}

func expectMCPDiaryPage(t *testing.T, result mcp.CallToolResult, expected mcpDiaryDay) {
	t.Helper()
	if result.IsError || len(result.Content) != 1 {
		t.Fatal("expected diary page in both channels")
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("expected text content")
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	var wanted, got any
	if err := json.Unmarshal(raw, &wanted); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(text.Text), &got); err != nil || !reflect.DeepEqual(got, wanted) {
		t.Fatal("text channel differs from exact projected fields")
	}
	if !reflect.DeepEqual(result.StructuredContent, wanted) {
		t.Fatal("structured channel differs from exact projected fields")
	}
}
