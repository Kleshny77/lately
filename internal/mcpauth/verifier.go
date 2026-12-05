package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	providerTimeout          = 5 * time.Second
	maxProviderResponseBytes = 1 << 20
	maxAccessTokenBytes      = 16 << 10
	maxIdentifierBytes       = 255
)

var ErrInvalidToken = errors.New("invalid MCP access token")

type Principal struct {
	Issuer   string
	Subject  string
	ClientID string
	Scopes   []string
}

type Verifier struct {
	tokenVerifier *oidc.IDTokenVerifier
	issuer        string
	resource      string
	clientIDs     map[string]struct{}
}

// ParseResourceURL validates the canonical upstream MCP URL.
func ParseResourceURL(raw string) (*url.URL, error) {
	return parseResourceURL(raw, "/mcp", "MCP")
}

// ParseAliceResourceURL validates the exact audience for the Alice webhook.
func ParseAliceResourceURL(raw string) (*url.URL, error) {
	return parseResourceURL(raw, "/alice/webhook", "Alice")
}

func parseResourceURL(raw, path, profile string) (*url.URL, error) {
	endpoint, err := parseHTTPSEndpoint(raw)
	if err != nil || endpoint.EscapedPath() != path || endpoint.Host != strings.ToLower(endpoint.Host) {
		return nil, errors.New(profile + " resource URL must be a canonical HTTPS URL with path " + path)
	}
	return endpoint, nil
}

// ParseWebOrigin validates the configured HTTPS origin for browser deep links.
func ParseWebOrigin(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	endpoint, err := parseHTTPSEndpoint(raw)
	if err != nil || (endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") {
		return "", errors.New("web origin must be an HTTPS URL without a path, query, fragment or user information")
	}
	return endpoint.Scheme + "://" + endpoint.Host, nil
}

func ValidOAuthClientID(clientID string) bool { return validIdentifier(clientID) }

// NewVerifier discovers the configured issuer's HTTPS keys. A supplied HTTP client
// contributes its trusted transport, while the verifier sets request bounds and redirect policy.
func NewVerifier(ctx context.Context, issuer, resource, clientID string, client *http.Client) (*Verifier, error) {
	return NewVerifierForClients(ctx, issuer, resource, []string{clientID}, client)
}

// NewVerifierForClients verifies tokens from registered clients against one issuer and resource.
func NewVerifierForClients(ctx context.Context, issuer, resource string, clientIDs []string, client *http.Client) (*Verifier, error) {
	mcpResource, err := NewMCPResource(resource, "")
	if err != nil {
		return nil, err
	}
	return mcpResource.NewVerifierForClients(ctx, issuer, clientIDs, client)
}

// NewVerifierForClients verifies tokens against this resource's selected audience.
func (r MCPResource) NewVerifierForClients(ctx context.Context, issuer string, clientIDs []string, client *http.Client) (*Verifier, error) {
	if r.audience == "" {
		return nil, errors.New("MCP OAuth resource is required")
	}
	return newVerifier(ctx, issuer, r.audience, clientIDs, "MCP", client)
}

// NewAliceVerifier uses a separate client and audience with the same access-token checks.
func NewAliceVerifier(ctx context.Context, issuer, resource, clientID string, client *http.Client) (*Verifier, error) {
	if _, err := ParseAliceResourceURL(resource); err != nil {
		return nil, err
	}
	return newVerifier(ctx, issuer, resource, []string{clientID}, "Alice", client)
}

func newVerifier(ctx context.Context, issuer, resource string, clientIDs []string, profile string, client *http.Client) (*Verifier, error) {
	issuerURL, err := parseHTTPSEndpoint(issuer)
	if err != nil {
		return nil, errors.New(profile + " OAuth issuer must be an HTTPS URL")
	}
	if len(clientIDs) == 0 {
		return nil, errors.New("no " + profile + " OAuth client IDs configured")
	}
	registeredClients := make(map[string]struct{}, len(clientIDs))
	for _, clientID := range clientIDs {
		if !ValidOAuthClientID(clientID) {
			return nil, errors.New("invalid " + profile + " OAuth client ID")
		}
		if _, exists := registeredClients[clientID]; exists {
			return nil, errors.New("duplicate " + profile + " OAuth client ID")
		}
		registeredClients[clientID] = struct{}{}
	}

	providerClient := newProviderClient(client)
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, providerClient), issuer)
	if err != nil {
		return nil, errors.New("could not discover the configured " + profile + " OAuth issuer")
	}
	var metadata struct {
		Issuer  string `json:"issuer"`
		JWKSURL string `json:"jwks_uri"`
	}
	if err := provider.Claims(&metadata); err != nil || metadata.Issuer != issuer {
		return nil, errors.New(profile + " OAuth discovery issuer does not match configuration")
	}
	keysURL, err := parseHTTPSEndpoint(metadata.JWKSURL)
	if err != nil || !strings.EqualFold(keysURL.Hostname(), issuerURL.Hostname()) ||
		httpsPort(keysURL) != httpsPort(issuerURL) {
		return nil, errors.New(profile + " OAuth issuer must publish its signing keys on the same HTTPS origin")
	}

	// The resource audience is independent of the OAuth client (azp).
	verifier := provider.VerifierContext(oidc.ClientContext(context.Background(), providerClient), &oidc.Config{
		ClientID:             resource,
		SupportedSigningAlgs: []string{oidc.RS256},
	})
	return &Verifier{tokenVerifier: verifier, issuer: issuer, resource: resource, clientIDs: registeredClients}, nil
}

func (v *Verifier) Verify(ctx context.Context, token string) (Principal, error) {
	if token == "" || len(token) > maxAccessTokenBytes {
		return Principal{}, ErrInvalidToken
	}
	verified, err := v.tokenVerifier.Verify(ctx, token)
	if err != nil {
		return Principal{}, ErrInvalidToken
	}

	var signed map[string]json.RawMessage
	if err := verified.Claims(&signed); err != nil || !isResourceAudience(signed["aud"], v.resource) {
		return Principal{}, ErrInvalidToken
	}

	var issuer, subject, clientID, tokenType, scope string
	var expiresAt, notBefore *int64
	// JWT claim names are case-sensitive. Decode the exact signed keys so
	// an unrelated extension cannot match through Go's struct name folding.
	for _, claim := range []struct {
		name   string
		target any
	}{
		{"iss", &issuer}, {"sub", &subject}, {"azp", &clientID},
		{"typ", &tokenType}, {"scope", &scope}, {"exp", &expiresAt},
		{"nbf", &notBefore},
	} {
		if value, present := signed[claim.name]; present {
			if err := json.Unmarshal(value, claim.target); err != nil {
				return Principal{}, ErrInvalidToken
			}
		}
	}
	_, clientRegistered := v.clientIDs[clientID]
	if issuer != v.issuer || !validIdentifier(subject) || tokenType != "Bearer" || !clientRegistered {
		return Principal{}, ErrInvalidToken
	}

	now := time.Now().Unix()
	if expiresAt == nil || *expiresAt <= now {
		return Principal{}, ErrInvalidToken
	}
	// The OIDC verifier allows a multi-minute nbf grace period. Access
	// starts only at the signed time in the Keycloak access token.
	if _, present := signed["nbf"]; present && (notBefore == nil || *notBefore > now) {
		return Principal{}, ErrInvalidToken
	}

	scopes, ok := parseScopes(scope)
	if !ok {
		return Principal{}, ErrInvalidToken
	}
	return Principal{
		Issuer:   issuer,
		Subject:  subject,
		ClientID: clientID,
		Scopes:   scopes,
	}, nil
}

func isResourceAudience(raw json.RawMessage, resource string) bool {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == resource
	}
	var audience []string
	return json.Unmarshal(raw, &audience) == nil && len(audience) == 1 && audience[0] == resource
}

func parseHTTPSEndpoint(raw string) (*url.URL, error) {
	endpoint, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "https://") || !validIdentifier(endpoint.Hostname()) || strings.Contains(endpoint.Hostname(), "%") ||
		endpoint.User != nil || strings.ContainsAny(raw, "?#") || endpoint.String() != raw ||
		strings.HasSuffix(endpoint.Host, ":") {
		return nil, errors.New("invalid HTTPS URL")
	}
	if port := endpoint.Port(); port != "" {
		if value, err := strconv.ParseUint(port, 10, 16); err != nil || value == 0 {
			return nil, errors.New("invalid HTTPS port")
		}
	}
	return endpoint, nil
}

func httpsPort(endpoint *url.URL) string {
	if port := endpoint.Port(); port != "" {
		return port
	}
	return "443"
}

func validIdentifier(value string) bool {
	if value == "" || len(value) > maxIdentifierBytes {
		return false
	}
	for i := range len(value) {
		if value[i] < '!' || value[i] > '~' {
			return false
		}
	}
	return true
}

func parseScopes(value string) ([]string, bool) {
	if value == "" {
		return nil, true
	}
	scopes := strings.Split(value, " ")
	for _, scope := range scopes {
		if scope == "" {
			return nil, false
		}
		for i := range len(scope) {
			if char := scope[i]; char < '!' || char > '~' || char == '"' || char == '\\' {
				return nil, false
			}
		}
	}
	return scopes, true
}

type providerTransport struct{ http.RoundTripper }

func (transport providerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.RoundTripper.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = http.MaxBytesReader(nil, response.Body, maxProviderResponseBytes)
	return response, nil
}

func newProviderClient(client *http.Client) *http.Client {
	transport := http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}
	return &http.Client{
		Transport: providerTransport{transport},
		Timeout:   providerTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
