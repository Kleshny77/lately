package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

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
