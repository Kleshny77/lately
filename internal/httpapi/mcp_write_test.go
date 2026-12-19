package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/nutrition"
)

func TestMealMCPCredentialScope(t *testing.T) {
	readKey, writeKey := syntheticMCPToken(mcpReadTokenPrefix), syntheticMCPToken(mcpWriteTokenPrefix)
	readHash, writeHash := sha256.Sum256([]byte(readKey)), sha256.Sum256([]byte(writeKey))
	for _, config := range []struct {
		name                string
		readHash, writeHash *[sha256.Size]byte
	}{
		{name: "both", readHash: &readHash, writeHash: &writeHash},
		{name: "only-read", readHash: &readHash},
		{name: "only-write", writeHash: &writeHash},
	} {
		t.Run(config.name, func(t *testing.T) {
			server := httptest.NewServer(NewMealMCPHandler(nil, owner, config.readHash, config.writeHash))
			t.Cleanup(server.Close)
			for _, credential := range []struct {
				key     string
				tools   []string
				allowed bool
			}{
				{readKey, []string{dailyProteinChangeTool, wakeFoodDayToolName, "get_meal", listMealsForDateTool}, config.readHash != nil},
				{writeKey, []string{"correct_meal_portion", recordPieceMealTool}, config.writeHash != nil},
			} {
				client, err := mealMCPClient(t.Context(), server.URL, credential.key)
				if !credential.allowed {
					if err == nil {
						_ = client.Close()
						t.Fatalf("credential for %v was accepted without its digest", credential.tools)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = client.Close() })
				tools, err := client.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				names := make([]string, 0, len(tools.Tools))
				for _, tool := range tools.Tools {
					names = append(names, tool.Name)
				}
				if !reflect.DeepEqual(names, credential.tools) {
					t.Fatalf("expected tools %v, got %v", credential.tools, names)
				}
			}
		})
	}
}

func TestCorrectMealPortionThroughMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	verifier, err := accounts.NewDevVerifier("synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, verifier, owner)
	rest := NewHandler(store, sessions)
	session, err := sessions.Login(t.Context(), "synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	restToken := session.AccessToken
	meal := decode[nutrition.Meal](t, requestWithToken(rest, restToken, http.MethodPost, "/v1/meals", "create-for-mcp-write", create), http.StatusCreated)
	path := "/v1/meals/" + meal.ID
	before := decode[nutrition.SyncSnapshot](t, requestWithToken(rest, restToken, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)

	readKey, writeKey := syntheticMCPToken(mcpReadTokenPrefix), syntheticMCPToken(mcpWriteTokenPrefix)
	readHash, writeHash := sha256.Sum256([]byte(readKey)), sha256.Sum256([]byte(writeKey))
	server := httptest.NewServer(NewMealMCPHandler(store, owner, &readHash, &writeHash))
	t.Cleanup(server.Close)
	read, err := mealMCPClient(t.Context(), server.URL, readKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = read.Close() })
	write, err := mealMCPClient(t.Context(), server.URL, writeKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = write.Close() })

	const operation = "correct-through-mcp"
	const body = `{"revision":1,"grams":28}`
	const tool = "correct_meal_portion"
	args := correctionArguments(strings.ToUpper(meal.ID), 28, meal.Revision, operation)
	expectMCPToolUnavailable(t, read, tool, args)
	expectMCPToolUnavailable(t, write, "get_meal", map[string]any{"meal_id": meal.ID})
	expectStatus(t, requestWithToken(rest, writeKey, http.MethodGet, path, "", ""), http.StatusUnauthorized)
	expectStatus(t, requestWithToken(rest, writeKey, http.MethodPatch, path+"/portion", operation, body), http.StatusUnauthorized)

	result := callMCPTool(t, write, tool, args)
	updatedResponse := requestWithToken(rest, restToken, http.MethodGet, path, "", "")
	updated := decode[nutrition.Meal](t, updatedResponse, http.StatusOK)
	want := decode[map[string]any](t, updatedResponse, http.StatusOK)
	if updated.ID != meal.ID || updated.Grams != 28 || updated.Revision != meal.Revision+1 ||
		updated.ProteinMg == nil || *updated.ProteinMg != 3500 || result.IsError || !reflect.DeepEqual(result.StructuredContent, want) {
		t.Fatalf("MCP correction %+v did not produce the expected REST meal %+v", result, updated)
	}
	replayed := callMCPTool(t, write, tool, args)
	if replayed.IsError || !reflect.DeepEqual(replayed.StructuredContent, want) {
		t.Fatalf("MCP retry changed the receipt: %+v", replayed)
	}
	restReplay := decode[map[string]any](t, requestWithToken(rest, restToken, http.MethodPatch, path+"/portion", operation, body), http.StatusOK)
	if !reflect.DeepEqual(restReplay, want) {
		t.Fatalf("REST retry changed the receipt: %+v", restReplay)
	}

	expectMCPToolError(t, callMCPTool(t, write, tool, correctionArguments(meal.ID, 32, 1, operation)), apiError{Code: "operation_id_reused"})
	expectMCPToolError(t, callMCPTool(t, write, tool, correctionArguments(meal.ID, 32, 1, "stale-mcp-command")), apiError{Code: "revision_conflict", Current: &updated})
	expectMCPToolError(t, callMCPTool(t, write, tool, correctionArguments(meal.ID, 0, 2, "bad-grams")), apiError{Code: "invalid_request", Field: "grams"})
	expectMCPToolError(t, callMCPTool(t, write, tool, correctionArguments(meal.ID, 32, 0, "bad-version")), apiError{Code: "invalid_request", Field: "revision"})
	expectMCPToolError(t, callMCPTool(t, write, tool, correctionArguments(meal.ID, 32, 2, "bad key")), apiError{Code: "invalid_request", Field: "idempotency_key"})

	for field, number := range map[string]json.RawMessage{"grams": json.RawMessage("32.0"), "revision": json.RawMessage("2.0")} {
		args := correctionArguments(meal.ID, 32, 2, "non-integer-format")
		args[field] = number
		expectMCPToolError(t, callMCPTool(t, write, tool, args), apiError{Code: "invalid_request", Field: field})
	}

	summary := decode[nutrition.Summary](t, requestWithToken(rest, restToken, http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != 3500 {
		t.Fatalf("unexpected summary after correction: %+v", summary)
	}
	revisions := decode[[]nutrition.Meal](t, requestWithToken(rest, restToken, http.MethodGet, path+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(revisions, []nutrition.Meal{meal, updated}) {
		t.Fatalf("expected one new meal revision: %+v", revisions)
	}
	after := "/v1/sync/changes?after=" + strconv.FormatInt(before.Cursor, 10)
	changes := decode[nutrition.SyncPage](t, requestWithToken(rest, restToken, http.MethodGet, after, "", ""), http.StatusOK)
	if len(changes.Changes) != 1 || changes.Cursor != before.Cursor+1 ||
		changes.Changes[0].MealID != meal.ID || !reflect.DeepEqual(changes.Changes[0].Meal, &updated) {
		t.Fatalf("expected one change for the corrected meal: %+v", changes)
	}

	input := nutrition.CreateMeal{Name: "Недоступная запись", Date: "2026-11-24", Grams: 25}
	foreign, err := store.Create(t.Context(), "other-account", "unavailable-for-mcp", input)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := store.Create(t.Context(), owner, "unavailable-for-mcp", input)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), owner, "delete-before-mcp", deleted.ID, deleted.Revision); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-000000000001", foreign.ID, deleted.ID} {
		result := callMCPTool(t, write, tool, correctionArguments(id, 28, 1, "correct-unavailable"))
		expectMCPToolError(t, result, apiError{Code: "meal_not_found"})
	}

	// The adjacent integer above this revision rounds down to it in float64.
	const roundedRevision = 1 << 53
	if _, err := pool.Exec(t.Context(), "UPDATE meals SET revision = $1 WHERE id = $2", int64(roundedRevision), meal.ID); err != nil {
		t.Fatal(err)
	}
	for _, revision := range []int64{maxMCPSafeInteger, roundedRevision + 1} {
		result := callMCPTool(t, write, tool, correctionArguments(meal.ID, 32, revision, "unsafe-revision"))
		expectMCPToolError(t, result, apiError{Code: "invalid_request", Field: "revision"})
	}
	stored, err := store.Meal(t.Context(), owner, meal.ID)
	if err != nil || stored.Revision != roundedRevision || stored.Grams != 28 {
		t.Fatalf("invalid revision changed the meal: %+v, error %v", stored, err)
	}
}

func correctionArguments(id string, grams int, revision int64, operation string) map[string]any {
	return map[string]any{"meal_id": id, "grams": grams, "revision": revision, "idempotency_key": operation}
}

func expectMCPToolUnavailable(t *testing.T, client *mcp.ClientSession, name string, arguments map[string]any) {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err == nil && (!result.IsError || result.StructuredContent != nil) {
		t.Fatalf("credential can call an unavailable tool: %+v", result)
	}
}

func expectMCPToolError(t *testing.T, result *mcp.CallToolResult, expected apiError) {
	t.Helper()
	if !result.IsError || result.StructuredContent != nil || len(result.Content) != 1 {
		t.Fatalf("expected a tool error, got %+v", result)
	}
	detail, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected text error, got %+v", result.Content[0])
	}
	var got apiError
	if err := json.Unmarshal([]byte(detail.Text), &got); err != nil {
		t.Fatalf("expected JSON error, got %q: %v", detail.Text, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("unexpected tool error: %+v, want %+v", got, expected)
	}
}
