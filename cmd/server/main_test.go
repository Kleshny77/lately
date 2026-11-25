package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestLocalMCPReadHash(t *testing.T) {
	hash := sha256.Sum256([]byte("synthetic-read-key"))
	encoded := hex.EncodeToString(hash[:])
	for _, mode := range []string{"development", "oidc"} {
		value, err := localMCPReadHash(mode, "")
		if err != nil || value != nil {
			t.Fatalf("MCP should be disabled without a digest in %s", mode)
		}
	}
	got, err := localMCPReadHash("development", encoded)
	if err != nil || got == nil || *got != hash {
		t.Fatalf("expected the configured digest, got error %v", err)
	}
	for _, value := range []string{encoded[2:], strings.Repeat("z", len(encoded))} {
		if _, err := localMCPReadHash("development", value); err == nil {
			t.Fatal("accepted an invalid digest")
		}
	}
	if _, err := localMCPReadHash("oidc", encoded); err == nil {
		t.Fatal("accepted a local MCP credential in OIDC mode")
	}
}
