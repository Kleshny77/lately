package accounts

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type oidcVerifier struct {
	issuer   string
	clientID string
	verifier *oidc.IDTokenVerifier
}

func isHTTPSEndpoint(raw string) bool {
	endpoint, err := url.Parse(raw)
	return err == nil && endpoint.Scheme == "https" && endpoint.Hostname() != "" &&
		endpoint.User == nil && endpoint.Fragment == ""
}

// NewOIDCVerifier discovers the configured issuer's keys. Login requests cannot
// choose a provider or override the audience.
func NewOIDCVerifier(ctx context.Context, issuer, clientID string) (Verifier, error) {
	if !isHTTPSEndpoint(issuer) || strings.ContainsAny(issuer, "?#") ||
		clientID == "" || strings.TrimSpace(clientID) != clientID {
		return nil, errors.New("invalid OIDC issuer or client ID")
	}
	// Discovery and key refresh both use a bounded client. Keeping its context
	// alive for the lifetime of the verifier allows signing keys to rotate.
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme != "https" || len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		KeysURL string `json:"jwks_uri"`
	}
	if err := provider.Claims(&metadata); err != nil || !isHTTPSEndpoint(metadata.KeysURL) {
		return nil, errors.New("the OIDC provider must advertise an HTTPS signing keys URL")
	}
	verifier := provider.VerifierContext(oidc.ClientContext(context.Background(), client), &oidc.Config{ClientID: clientID})
	return oidcVerifier{issuer: issuer, clientID: clientID, verifier: verifier}, nil
}

func (v oidcVerifier) Verify(ctx context.Context, credential string) (Identity, error) {
	token, err := v.verifier.Verify(ctx, credential)
	if err != nil || token.Issuer != v.issuer || len(token.Audience) != 1 || token.Subject == "" || token.Nonce == "" {
		return Identity{}, ErrUnauthorized
	}
	var claims struct {
		AuthorizedParty string `json:"azp"`
	}
	if err := token.Claims(&claims); err != nil ||
		(claims.AuthorizedParty != "" && claims.AuthorizedParty != v.clientID) ||
		token.IssuedAt.IsZero() || token.IssuedAt.After(time.Now().Add(time.Minute)) {
		return Identity{}, ErrUnauthorized
	}
	return Identity{Issuer: token.Issuer, Subject: token.Subject, Nonce: token.Nonce}, nil
}

type devVerifier struct {
	digest [sha256.Size]byte
}

func NewDevVerifier(credential string) (Verifier, error) {
	if len(credential) < 24 || strings.TrimSpace(credential) != credential {
		return nil, errors.New("DAILY_DEV_TOKEN must have at least 24 characters and no surrounding whitespace")
	}
	return devVerifier{digest: sha256.Sum256([]byte(credential))}, nil
}

func (v devVerifier) Verify(_ context.Context, credential string) (Identity, error) {
	provided := sha256.Sum256([]byte(credential))
	if subtle.ConstantTimeCompare(provided[:], v.digest[:]) != 1 {
		return Identity{}, ErrUnauthorized
	}
	return Identity{Issuer: "local-development", Subject: "local-development"}, nil
}
