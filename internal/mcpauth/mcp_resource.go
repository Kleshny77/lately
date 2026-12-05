package mcpauth

import (
	"errors"
	"net/url"
	"regexp"
)

const openAITunnelResourcePrefix = "https://api.openai.com/v1/mcp/"

var openAITunnelID = regexp.MustCompile(`^tunnel_(?:[a-z0-9]{4}_)?[a-z0-9]{32}$`)

// MCPResource holds the server's discovery endpoint and the only accepted token audience.
type MCPResource struct {
	upstream url.URL
	audience string
}

// NewMCPResource derives the external audience only for an explicitly configured tunnel.
func NewMCPResource(upstreamURL, tunnelID string) (MCPResource, error) {
	upstream, err := ParseResourceURL(upstreamURL)
	if err != nil {
		return MCPResource{}, err
	}
	audience := upstreamURL
	if tunnelID != "" {
		if !openAITunnelID.MatchString(tunnelID) {
			return MCPResource{}, errors.New("invalid OpenAI Secure MCP Tunnel ID")
		}
		audience = openAITunnelResourcePrefix + tunnelID
	}
	return MCPResource{upstream: *upstream, audience: audience}, nil
}

func (r MCPResource) UpstreamURL() url.URL { return r.upstream }

func (r MCPResource) Audience() string { return r.audience }
