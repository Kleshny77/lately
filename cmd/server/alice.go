package main

import (
	"fmt"
	"slices"

	"lately/internal/alice"
	"lately/internal/mcpauth"
)

const (
	aliceOAuthResourceSetting = "DAILY_ALICE_OAUTH_RESOURCE_URL"
	aliceOAuthClientSetting   = "DAILY_ALICE_OAUTH_CLIENT_ID"
	aliceSkillSetting         = "DAILY_ALICE_SKILL_ID"
)

func validateAliceSettings(authMode string, binding alice.Binding, appClientID string, mcpClientIDs ...string) error {
	switch {
	case binding.Resource == "" && binding.ClientID == "" && binding.SkillID == "":
		return nil
	case authMode != "oidc":
		return fmt.Errorf("%s, %s and %s require OIDC authentication", aliceOAuthResourceSetting, aliceOAuthClientSetting, aliceSkillSetting)
	case binding.Resource == "" || binding.ClientID == "" || binding.SkillID == "":
		return fmt.Errorf("set %s, %s and %s together", aliceOAuthResourceSetting, aliceOAuthClientSetting, aliceSkillSetting)
	}
	if _, err := mcpauth.ParseAliceResourceURL(binding.Resource); err != nil {
		return fmt.Errorf("%s: %w", aliceOAuthResourceSetting, err)
	}
	if !mcpauth.ValidOAuthClientID(binding.ClientID) || binding.ClientID == appClientID || slices.Contains(mcpClientIDs, binding.ClientID) {
		return fmt.Errorf("%s must name a valid separate OAuth client", aliceOAuthClientSetting)
	}
	if !alice.ValidProtocolID(binding.SkillID) {
		return fmt.Errorf("%s must be a valid skill identifier", aliceSkillSetting)
	}
	return nil
}
