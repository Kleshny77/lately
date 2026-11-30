package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

func TestValidateMCPOAuthSettings(t *testing.T) {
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
			err := validateMCPOAuthSettings(tt.mode, tt.resource, tt.clientID, appClient, tt.subject)
			if (err != nil) != tt.wantError {
				t.Fatalf("validateMCPOAuthSettings() error = %v, want error = %t", err, tt.wantError)
			}
		})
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
