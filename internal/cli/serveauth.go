package cli

import (
	"errors"
	"fmt"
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
}

// serveAuthDefaults reads the REALISM_BENCH_OIDC_* / REALISM_BENCH_VOTER_SALT /
// REALISM_BENCH_REQUIRE_VERIFIED_VOTES environment, which the matching flags override.
func serveAuthDefaults(getenv func(string) string) (serveAuthConfig, error) {
	c := serveAuthConfig{
		Issuer:    strings.TrimSpace(getenv("REALISM_BENCH_OIDC_ISSUER")),
		JWKSURL:   strings.TrimSpace(getenv("REALISM_BENCH_OIDC_JWKS_URL")),
		Audiences: getenv("REALISM_BENCH_OIDC_AUDIENCES"),
		VoterSalt: getenv("REALISM_BENCH_VOTER_SALT"),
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
func newServeIDVerifier(c serveAuthConfig) (*idauth.Verifier, error) {
	auds := splitAudiences(c.Audiences)
	salt := []byte(c.VoterSalt)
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
