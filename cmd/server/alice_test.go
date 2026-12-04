package main

import (
	"testing"

	"lately/internal/alice"
)

func TestValidateAliceSettings(t *testing.T) {
	const resource = "https://voice.example.test/alice/webhook"
	const appClient = "app-client"
	const mcpClient = "mcp-client"
	const otherMCPClient = "other-mcp-client"
	const aliceClient = "alice-client"
	for _, test := range []struct {
		name, mode, url, client, skill string
		wantError                      bool
	}{
		{"disabled", "development", "", "", "", false},
		{"enabled", "oidc", resource, aliceClient, "test-skill", false},
		{"development", "development", resource, aliceClient, "test-skill", true},
		{"partial", "oidc", resource, aliceClient, "", true},
		{"only-skill", "oidc", "", "", "test-skill", true},
		{"wrong-path", "oidc", "https://voice.example.test/mcp", aliceClient, "test-skill", true},
		{"encoded-path", "oidc", "https://voice.example.test/alice/%77ebhook", aliceClient, "test-skill", true},
		{"insecure", "oidc", "http://voice.example.test/alice/webhook", aliceClient, "test-skill", true},
		{"query", "oidc", resource + "?", aliceClient, "test-skill", true},
		{"same-app-client", "oidc", resource, appClient, "test-skill", true},
		{"same-mcp-client", "oidc", resource, mcpClient, "test-skill", true},
		{"same-additional-mcp-client", "oidc", resource, otherMCPClient, "test-skill", true},
		{"invalid-client", "oidc", resource, "alice client", "test-skill", true},
		{"invalid-skill", "oidc", resource, aliceClient, "bad skill", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := alice.Binding{Resource: test.url, ClientID: test.client, SkillID: test.skill}
			if err := validateAliceSettings(test.mode, binding, appClient, mcpClient, otherMCPClient); (err != nil) != test.wantError {
				t.Fatalf("validation error=%v, want error=%t", err, test.wantError)
			}
		})
	}
}
