package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"automagik.si/lmark/internal/idauth"
)

// serveAuthConfig is the Automagik ID verified-voting configuration of `serve` / `view`.
type serveAuthConfig struct {
	Issuer          string
	JWKSURL         string
	Audiences       string // comma-separated OAuth client IDs
	VoterSalt       string
	RequireVerified bool

	// OAuth backend-for-frontend login (confidential web client).
	ClientID     string
	ClientSecret string
	AuthorizeURL string
	TokenURL     string
	RedirectURI  string
}

// serveAuthDefaults reads the REALISM_BENCH_OIDC_* (including the BFF client ID, secret and
// endpoints) / REALISM_BENCH_VOTER_SALT /
// REALISM_BENCH_REQUIRE_VERIFIED_VOTES environment, which the matching flags override.
func serveAuthDefaults(getenv func(string) string) (serveAuthConfig, error) {
	c := serveAuthConfig{
		Issuer:    strings.TrimSpace(getenv("REALISM_BENCH_OIDC_ISSUER")),
		JWKSURL:   strings.TrimSpace(getenv("REALISM_BENCH_OIDC_JWKS_URL")),
		Audiences: getenv("REALISM_BENCH_OIDC_AUDIENCES"),
		VoterSalt: getenv("REALISM_BENCH_VOTER_SALT"),

		ClientID:     strings.TrimSpace(getenv("REALISM_BENCH_OIDC_CLIENT_ID")),
		ClientSecret: getenv("REALISM_BENCH_OIDC_CLIENT_SECRET"),
		AuthorizeURL: strings.TrimSpace(getenv("REALISM_BENCH_OIDC_AUTHORIZE_URL")),
		TokenURL:     strings.TrimSpace(getenv("REALISM_BENCH_OIDC_TOKEN_URL")),
		RedirectURI:  strings.TrimSpace(getenv("REALISM_BENCH_OIDC_REDIRECT_URI")),
	}
	if c.AuthorizeURL == "" {
		c.AuthorizeURL = idauth.DefaultAuthorizeURL
	}
	if c.TokenURL == "" {
		c.TokenURL = idauth.DefaultTokenURL
	}
	if c.RedirectURI == "" {
		c.RedirectURI = idauth.DefaultRedirectURI
	}
	if c.Issuer == "" {
		c.Issuer = idauth.DefaultIssuer
	}
	if c.JWKSURL == "" {
		c.JWKSURL = idauth.DefaultJWKSURL
	}
	if raw := strings.TrimSpace(getenv("REALISM_BENCH_REQUIRE_VERIFIED_VOTES")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return serveAuthConfig{}, errors.New("REALISM_BENCH_REQUIRE_VERIFIED_VOTES must be a boolean")
		}
		c.RequireVerified = b
	}
	return c, nil
}

func splitAudiences(raw string) []string {
	var out []string
	for _, a := range strings.Split(raw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// newServeIDVerifier builds the passkey verifier, or returns nil when verified voting is off. It
// fails closed: audiences without a valid voter salt, a salt without audiences, or required
// verified votes without both are configuration errors, never a silent fallback to unverified.
// Errors never echo the salt.
//
// With a BFF client ID, the audiences default to that client ID; explicit audiences must include it.
func newServeIDVerifier(c serveAuthConfig) (*idauth.Verifier, error) {
	auds := splitAudiences(c.Audiences)
	salt := []byte(c.VoterSalt)
	if err := checkServeOAuthPair(c); err != nil {
		return nil, err
	}
	if clientID := strings.TrimSpace(c.ClientID); clientID != "" {
		if len(salt) == 0 {
			return nil, errors.New("--oidc-client-id needs --voter-salt (REALISM_BENCH_VOTER_SALT): it keys the voter session cookie")
		}
		switch {
		case len(auds) == 0:
			auds = []string{clientID}
		case !slices.Contains(auds, clientID):
			return nil, errors.New("--oidc-audiences must include --oidc-client-id")
		}
	}
	switch {
	case len(auds) == 0 && c.RequireVerified:
		return nil, errors.New("--require-verified-votes needs --oidc-audiences and --voter-salt")
	case len(auds) == 0 && len(salt) > 0:
		return nil, errors.New("--voter-salt is set but --oidc-audiences is empty: verified voting would be silently off")
	case len(auds) == 0:
		return nil, nil
	case len(salt) < idauth.MinVoterSaltBytes:
		return nil, fmt.Errorf("--oidc-audiences needs --voter-salt (REALISM_BENCH_VOTER_SALT) of at least %d bytes", idauth.MinVoterSaltBytes)
	}
	v, err := idauth.NewVerifier(idauth.Config{
		Issuer:    c.Issuer,
		JWKSURL:   c.JWKSURL,
		Audiences: auds,
		VoterSalt: salt,
	})
	if err != nil {
		return nil, fmt.Errorf("verified voting: %w", err)
	}
	return v, nil
}

// checkServeOAuthPair requires the BFF client ID and secret to be set together.
func checkServeOAuthPair(c serveAuthConfig) error {
	hasID, hasSecret := strings.TrimSpace(c.ClientID) != "", c.ClientSecret != ""
	switch {
	case hasID && !hasSecret:
		return errors.New("--oidc-client-id needs --oidc-client-secret (REALISM_BENCH_OIDC_CLIENT_SECRET)")
	case hasSecret && !hasID:
		return errors.New("--oidc-client-secret is set but --oidc-client-id is empty")
	}
	return nil
}

// newServeOAuthClient builds the BFF login client on top of v, or returns nil when no client ID
// is configured. Errors never echo the client secret or the voter salt.
func newServeOAuthClient(c serveAuthConfig, v *idauth.Verifier) (*idauth.OAuthClient, error) {
	if err := checkServeOAuthPair(c); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return nil, nil
	}
	if v == nil {
		return nil, errors.New("--oidc-client-id needs verified voting (--voter-salt)")
	}
	oc, err := idauth.NewOAuthClient(idauth.OAuthConfig{
		Verifier:     v,
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		AuthorizeURL: c.AuthorizeURL,
		TokenURL:     c.TokenURL,
		RedirectURI:  c.RedirectURI,
	})
	if err != nil {
		return nil, fmt.Errorf("oauth login: %w", err)
	}
	return oc, nil
}
