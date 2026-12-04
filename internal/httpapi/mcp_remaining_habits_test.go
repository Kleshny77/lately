package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/diary"
	"lately/internal/habits"
	"lately/internal/mcpauth"
)

func TestRemainingHabitsThroughOAuthMCP(t *testing.T) {
	nutritionStore, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	habitStore := habits.NewStore(pool)
	if err := habitStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	diaryStore := diary.NewStore(pool)
	if err := diaryStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const day = "2024-02-29"
	const other = "other-account"
	vitamins, _, err := habitStore.CreateHabitWithID(ctx, owner, "00000000-0000-0000-0000-000000000001", "Витамины")
	if err != nil {
		t.Fatal(err)
	}
	teeth, _, err := habitStore.CreateCompoundHabitWithID(ctx, owner, "00000000-0000-0000-0000-000000000002",
		"Зубы", day, []string{"Утро", "Перед сном"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := habitStore.CreateHabit(ctx, other, "Чужая цель")
	if err != nil {
		t.Fatal(err)
	}
	if err := habitStore.SetGoal(ctx, owner, vitamins.ID, day, new(2)); err != nil {
		t.Fatal(err)
	}
	if err := habitStore.SetGoal(ctx, other, foreign.ID, day, new(3)); err != nil {
		t.Fatal(err)
	}

	binding := mcpauth.GrantBinding{Issuer: diaryMCPIssuer, Subject: "owner-subject", ClientID: "owner-client", Resource: diaryMCPResource}
	sibling := binding
	sibling.ClientID = "sibling-client"
	foreignBinding := binding
	foreignBinding.Subject, foreignBinding.ClientID = "foreign-subject", "foreign-client"
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3), ($1, $4, $5)`, binding.Issuer, binding.Subject, owner, foreignBinding.Subject, other); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	for _, link := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{owner, binding}, {owner, sibling}, {other, foreignBinding}} {
		if _, err := grants.Set(ctx, link.account, link.binding, []string{mcpauth.ScopeRead}); err != nil {
			t.Fatal(err)
		}
	}
	if err := grants.SetDiaryAccess(ctx, owner, binding, mcpauth.DiaryAccessEvents); err != nil {
		t.Fatal(err)
	}
	if err := grants.SetHabitsAccess(ctx, other, foreignBinding, true); err != nil {
		t.Fatal(err)
	}
	principal := func(binding mcpauth.GrantBinding, scopes ...string) mcpauth.Principal {
		return mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
	}
	verifier := oauthReadTestVerifier{
		"both":           principal(binding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead, mcpauth.ScopeHabitsRead),
		"without-habits": principal(binding, mcpauth.ScopeRead, mcpauth.ScopeDiaryRead),
		"habits-only":    principal(binding, mcpauth.ScopeHabitsRead),
		"sibling":        principal(sibling, mcpauth.ScopeRead, mcpauth.ScopeHabitsRead),
		"foreign":        principal(foreignBinding, mcpauth.ScopeHabitsRead),
	}
	handler, err := NewOAuthMCPHandlerWithOptions(nutritionStore, binding.Resource, binding.Issuer, verifier, grants,
		OAuthMCPOptions{HabitStore: habitStore, DiaryStore: diaryStore})
	if err != nil {
		t.Fatal(err)
	}

	discovery := httptest.NewRecorder()
	handler.ServeHTTP(discovery, httptest.NewRequest(http.MethodGet, "https://mcp.example.test"+MCPOAuthMetadataPath, nil))
	if meta := decode[protectedResourceMetadata](t, discovery, http.StatusOK); !slices.Contains(meta.ScopesSupported, mcpauth.ScopeHabitsRead) {
		t.Fatalf("habit scope missing from discovery: %+v", meta)
	}
	list := func(credential string, want ...string) {
		t.Helper()
		w := diaryMCPRequest(t, handler, credential, "tools/list", nil)
		reply := decode[diaryMCPReply](t, w, http.StatusOK)
		var tools mcp.ListToolsResult
		if err := json.Unmarshal(reply.Result, &tools); err != nil || len(tools.Tools) != len(want) {
			t.Fatalf("unexpected tools: %s (%v)", reply.Result, err)
		}
		for _, tool := range tools.Tools {
			if !slices.Contains(want, tool.Name) || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatalf("unexpected tool: %+v", tool)
			}
		}
	}
	params := map[string]any{"name": remainingHabitsTool, "arguments": map[string]any{"date": day}}
	call := func(credential string) habits.RemainingHabitPage {
		t.Helper()
		w := diaryMCPRequest(t, handler, credential, "tools/call", params)
		reply := decode[diaryMCPReply](t, w, http.StatusOK)
		var result struct {
			IsError           bool                      `json:"isError"`
			StructuredContent habits.RemainingHabitPage `json:"structuredContent"`
		}
		if err := json.Unmarshal(reply.Result, &result); err != nil || result.IsError || reply.Error != nil {
			t.Fatalf("unexpected habit result: %+v (%v)", reply, err)
		}
		return result.StructuredContent
	}
	baseTools := []string{"get_meal", dailyProteinChangeTool, listMealsForDateTool, wakeFoodDayToolName, diaryDayToolName}
	list("both", baseTools...)
	expectStatus(t, diaryMCPRequest(t, handler, "habits-only", "tools/call", params), http.StatusForbidden)

	managed := NewMCPHabitsGrantManagementHandler(testSessions{account: owner}, binding, grants)
	otherManaged := NewMCPHabitsGrantManagementHandler(testSessions{account: other}, binding, grants)
	expectUnauthorized(t, requestWithToken(managed, "both", http.MethodPut, MCPHabitsGrantPath, "", `{"enabled":true}`))
	expectStatus(t, request(otherManaged, http.MethodPut, MCPHabitsGrantPath, "", `{"enabled":true}`), http.StatusForbidden)
	checkAccess := func(method, body string, want bool) {
		t.Helper()
		w := request(managed, method, MCPHabitsGrantPath, "", body)
		if got := decode[mcpHabitsGrantAccess](t, w, http.StatusOK); got.Enabled != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected access response: %+v %v", got, w.Header())
		}
	}
	checkAccess(http.MethodGet, "", false)
	for _, invalidBody := range []string{`{"enabled":null}`, `{"enabled":true,"enabled":false}`, `{"enabled":"false"}`} {
		expectStatus(t, request(managed, http.MethodPut, MCPHabitsGrantPath, "", invalidBody), http.StatusBadRequest)
	}
	checkAccess(http.MethodPut, `{"enabled":true}`, true)
	checkAccess(http.MethodGet, "", true)
	list("without-habits", baseTools...)
	list("sibling", "get_meal", dailyProteinChangeTool, listMealsForDateTool, wakeFoodDayToolName)
	list("habits-only", remainingHabitsTool)
	list("both", append(slices.Clone(baseTools), remainingHabitsTool)...)

	rest := NewHandlerWithHabits(nutritionStore, testSessions{account: owner}, habitStore)
	getDayParts := func() habitDayPartsResponse {
		t.Helper()
		return decode[habitDayPartsResponse](t,
			request(rest, http.MethodGet, "/v1/habits/"+teeth.ID+"/parts?date="+day, "", ""), http.StatusOK)
	}
	expectHabitCompletionAccepted(t, request(rest, http.MethodPut, "/v1/habits/"+vitamins.ID+"/completions/"+completionTestID, "", habitCompletionBody))
	expectHabitCompletionAccepted(t, request(rest, http.MethodPut, habitPartCompletionPath(teeth.ID, teeth.Parts[0].ID, day), "", ""))
	want := habits.RemainingHabitPage{Date: day, Habits: []habits.RemainingHabit{
		{ID: vitamins.ID, Name: "Витамины", Kind: "simple", RemainingCount: 1, Parts: []habits.RemainingHabitPart{}},
		{ID: teeth.ID, Name: "Зубы", Kind: "compound", RemainingCount: 1, Parts: []habits.RemainingHabitPart{{ID: teeth.Parts[1].ID, Name: "Перед сном"}}},
	}}
	if got, parts := call("habits-only"), getDayParts(); !reflect.DeepEqual(got, want) ||
		len(parts.Parts) != 2 || parts.Goal == nil || int64(*parts.Goal)-parts.CompletedCount != got.Habits[1].RemainingCount || parts.Parts[1].Completed {
		t.Fatalf("remaining does not match app marks: %+v, parts %+v (want %+v)", got, parts, want)
	}
	if got := call("foreign"); len(got.Habits) != 1 || got.Habits[0].ID != foreign.ID || got.Habits[0].RemainingCount != 3 {
		t.Fatalf("foreign connection did not receive just its own goal: %+v", got)
	}
	expectHabitCompletionAccepted(t, request(rest, http.MethodPut, "/v1/habits/"+vitamins.ID+"/completions/"+anotherCompletionID, "", habitCompletionBody))
	expectHabitCompletionAccepted(t, request(rest, http.MethodPut, habitPartCompletionPath(teeth.ID, teeth.Parts[1].ID, day), "", ""))
	if got := call("both"); got.Date != day || got.Habits == nil || len(got.Habits) != 0 || got.NextAfter != nil {
		t.Fatalf("completed goals remain in the tool: %+v", got)
	}
	checkAccess(http.MethodPut, `{"enabled":false}`, false)
	list("both", baseTools...)
	expectStatus(t, diaryMCPRequest(t, handler, "habits-only", "tools/call", params), http.StatusForbidden)
}
