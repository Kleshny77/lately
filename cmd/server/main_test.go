package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"lately/internal/mcpauth"
)

func TestLoadInventoryLocation(t *testing.T) {
	for _, name := range []string{"", "UTC"} {
		got, err := loadInventoryLocation(name)
		if err != nil || got != time.UTC {
			t.Fatalf("inventory location %q = %v, %v", name, got, err)
		}
	}
	got, err := loadInventoryLocation("America/Los_Angeles")
	instant := time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC)
	if err != nil || instant.In(got).Format(time.DateOnly) != "2026-03-07" {
		t.Fatalf("inventory location should retain the local calendar day: %v, %v", got, err)
	}
	for _, name := range []string{"Local", "localtime", "posixrules", "right/UTC", "+03:00", "Europe/NoSuchCity", " UTC ", "../UTC"} {
		got, err := loadInventoryLocation(name)
		if got != nil || err == nil || !strings.Contains(err.Error(), inventoryTimezoneSetting) {
			t.Fatalf("invalid time zone %q = %v, %v", name, got, err)
		}
	}
}

func TestLocalMCPTokenHash(t *testing.T) {
	hash := sha256.Sum256([]byte("synthetic-key"))
	encoded := hex.EncodeToString(hash[:])
	for _, setting := range []string{mcpReadHashSetting, mcpWriteHashSetting} {
		t.Run(setting, func(t *testing.T) {
			for _, mode := range []string{"development", "oidc"} {
				value, err := localMCPTokenHash(mode, setting, "")
				if err != nil || value != nil {
					t.Fatalf("MCP should be disabled without a digest in %s", mode)
				}
			}
			got, err := localMCPTokenHash("development", setting, encoded)
			if err != nil || got == nil || *got != hash {
				t.Fatalf("expected the configured digest, got error %v", err)
			}
			for _, value := range []string{encoded[2:], strings.Repeat("z", len(encoded))} {
				if _, err := localMCPTokenHash("development", setting, value); err == nil || !strings.Contains(err.Error(), setting) {
					t.Fatal("invalid digest must be rejected with the relevant setting")
				}
			}
			if _, err := localMCPTokenHash("oidc", setting, encoded); err == nil {
				t.Fatal("accepted a local MCP credential in OIDC mode")
			}
		})
	}
}

func TestConfiguredMCPOAuthResource(t *testing.T) {
	const upstream = "https://mcp.example.test/mcp"
	const tunnelID = "tunnel_0123456789abcdef0123456789abcdef"
	for _, tt := range []struct {
		name, upstream, tunnelID, audience string
		wantError                          bool
	}{
		{name: "disabled"},
		{name: "direct", upstream: upstream, audience: upstream},
		{name: "tunnel", upstream: upstream, tunnelID: tunnelID, audience: "https://api.openai.com/v1/mcp/" + tunnelID},
		{name: "tunnel without profile", tunnelID: tunnelID, wantError: true},
		{name: "invalid tunnel", upstream: upstream, tunnelID: "other", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resource, err := configuredMCPOAuthResource(tt.upstream, tt.tunnelID)
			if resource.Audience() != tt.audience || (err != nil) != tt.wantError {
				t.Fatalf("audience %q, error %v", resource.Audience(), err)
			}
			if tt.wantError && !strings.Contains(err.Error(), mcpOAuthTunnelSetting) {
				t.Fatalf("the error must name the tunnel setting: %v", err)
			}
		})
	}
}

func TestConfiguredMCPOAuthClientIDs(t *testing.T) {
	const resource = "https://mcp.example.test/mcp"
	const appClient = "lately-app"
	const oauthClient = "lately-claude"

	for _, tt := range []struct {
		name, mode, resource, clientID, subject string
		wantError                               bool
	}{
		{"disabled in development", "development", "", "", "", false},
		{"disabled in oidc", "oidc", "", "", "", false},
		{"enabled in oidc", "oidc", resource, oauthClient, "", false},
		{"owner in oidc", "oidc", resource, oauthClient, "synthetic-owner", false},
		{"owner without oauth profile", "oidc", "", "", "synthetic-owner", true},
		{"owner in development", "development", resource, oauthClient, "synthetic-owner", true},
		{"owner with space", "oidc", resource, oauthClient, "owner name", true},
		{"development disallowed", "development", resource, oauthClient, "", true},
		{"client missing", "oidc", resource, "", "", true},
		{"resource missing", "oidc", "", oauthClient, "", true},
		{"wrong path", "oidc", "https://mcp.example.test/rest", oauthClient, "", true},
		{"insecure scheme", "oidc", "http://mcp.example.test/mcp", oauthClient, "", true},
		{"query disallowed", "oidc", resource + "?unexpected=yes", oauthClient, "", true},
		{"first-party client disallowed", "oidc", resource, appClient, "", true},
		{"whitespace disallowed", "oidc", resource, " " + oauthClient, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clientIDs, err := configuredMCPOAuthClientIDs(tt.mode, tt.resource, tt.clientID, "", appClient, tt.subject)
			if (err != nil) != tt.wantError {
				t.Fatalf("configuredMCPOAuthClientIDs() error = %v, want error = %t", err, tt.wantError)
			}
			if err == nil && tt.clientID != "" && !slices.Equal(clientIDs, []string{tt.clientID}) {
				t.Fatalf("expected just the primary client ID, got %v", clientIDs)
			}
			if (err != nil || tt.clientID == "") && len(clientIDs) != 0 {
				t.Fatalf("expected no registered clients, got %v", clientIDs)
			}
		})
	}
}

func TestConfiguredAdditionalMCPOAuthClientIDs(t *testing.T) {
	const resource = "https://mcp.example.test/mcp"
	const primary = "primary-client"
	const app = "app-client"
	for _, tt := range []struct {
		name, setting string
		want          []string
	}{
		{name: "empty list", setting: `[]`, want: []string{primary}},
		{name: "registered IDs", setting: `["other/client,+%", "branch-client"]`, want: []string{primary, "other/client,+%", "branch-client"}},
		{name: "wrong list type", setting: `"client"`},
		{name: "malformed JSON", setting: `["other"`},
		{name: "second JSON value", setting: `["other"] []`},
		{name: "null array", setting: `null`},
		{name: "null item", setting: `[null]`},
		{name: "numeric item", setting: `[1]`},
		{name: "empty item", setting: `[""]`},
		{name: "whitespace in item", setting: `["other client"]`},
		{name: "unicode item", setting: `["отдельный-клиент"]`},
		{name: "duplicate item", setting: `["other","other"]`},
		{name: "decoded duplicate", setting: `["other","\u006fther"]`},
		{name: "primary overlap", setting: `["primary-client"]`},
		{name: "app overlap", setting: `["app-client"]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := configuredMCPOAuthClientIDs("oidc", resource, primary, tt.setting, app, "")
			if tt.want == nil {
				if got != nil || err == nil || !strings.Contains(err.Error(), mcpOAuthAdditionalSetting) {
					t.Fatalf("expected additional client configuration error, got clients=%v error=%v", got, err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("clients=%v error=%v, want %v", got, err, tt.want)
			}
		})
	}
	for _, mode := range []string{"oidc", "development"} {
		got, err := configuredMCPOAuthClientIDs(mode, "", "", `["other"]`, app, "")
		if got != nil || err == nil || !strings.Contains(err.Error(), mcpOAuthAdditionalSetting) {
			t.Fatalf("expected additional clients to require OAuth MCP in %s, got clients=%v error=%v", mode, got, err)
		}
	}
}

func TestOwnerGrantResolverDeniesPreviousOwner(t *testing.T) {
	resolver := ownerGrantResolver{subject: "configured-owner"}
	principal := mcpauth.Principal{Subject: "previous-owner"}
	// A persisted grant cannot bring the previous owner past the configured pin.
	if _, err := resolver.Resolve(t.Context(), "https://mcp.example.test/mcp", principal); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("previous owner lookup returned %v", err)
	}
}

func TestConfiguredTelegramVerifierRequiresOIDCAfterOptIn(t *testing.T) {
	const fixture = "1234:telegram-config-fixture"
	for _, mode := range []string{"", "development", "oidc"} {
		verifier, err := configuredTelegramVerifier(mode, "")
		if verifier != nil || err != nil {
			t.Fatalf("an empty %s should disable Telegram linking in %q", telegramBotTokenSetting, mode)
		}
	}
	verifier, err := configuredTelegramVerifier("oidc", fixture)
	if verifier == nil || err != nil {
		t.Fatal("OIDC with a token should enable Telegram linking")
	}

	for _, test := range []struct{ mode, token string }{
		{"development", fixture},
		{"", fixture},
		{"oidc", " \t "},
		{"oidc", " " + fixture},
		{"oidc", fixture + "\n"},
		{"oidc", "1234:fixture token"},
	} {
		verifier, err := configuredTelegramVerifier(test.mode, test.token)
		if verifier != nil || err == nil || !strings.Contains(err.Error(), telegramBotTokenSetting) ||
			strings.Contains(err.Error(), fixture) || strings.Contains(err.Error(), test.token) {
			t.Fatal("invalid Telegram configuration was accepted or exposed its value")
		}
	}
}
