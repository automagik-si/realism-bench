package cli

import (
	"strings"
	"testing"

	"automagik.si/lmark/internal/idauth"
)

const testVoterSalt = "a-sufficiently-long-voter-salt"

func TestServeAuthDefaultsFromEnv(t *testing.T) {
	c, err := serveAuthDefaults(envFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != idauth.DefaultIssuer || c.JWKSURL != idauth.DefaultJWKSURL || c.Audiences != "" || c.VoterSalt != "" || c.RequireVerified {
		t.Fatalf("unexpected defaults %+v", c)
	}
	c, err = serveAuthDefaults(envFrom(map[string]string{
		"REALISM_BENCH_OIDC_ISSUER":            "https://id.example.test/api/auth",
		"REALISM_BENCH_OIDC_JWKS_URL":          "https://id.example.test/api/auth/jwks",
		"REALISM_BENCH_OIDC_AUDIENCES":         "web, cli",
		"REALISM_BENCH_VOTER_SALT":             testVoterSalt,
		"REALISM_BENCH_REQUIRE_VERIFIED_VOTES": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != "https://id.example.test/api/auth" || c.JWKSURL != "https://id.example.test/api/auth/jwks" ||
		c.Audiences != "web, cli" || c.VoterSalt != testVoterSalt || !c.RequireVerified {
		t.Fatalf("env not applied: %+v", c)
	}
	if _, err := serveAuthDefaults(envFrom(map[string]string{"REALISM_BENCH_REQUIRE_VERIFIED_VOTES": "maybe"})); err == nil {
		t.Fatal("a non-boolean REALISM_BENCH_REQUIRE_VERIFIED_VOTES must be rejected")
	}
}

func TestNewServeIDVerifierFailsClosed(t *testing.T) {
	base := serveAuthConfig{Issuer: idauth.DefaultIssuer, JWKSURL: idauth.DefaultJWKSURL}

	v, err := newServeIDVerifier(base)
	if err != nil || v != nil {
		t.Fatalf("no audiences and no salt should leave verified voting off: %v %v", v, err)
	}

	bad := map[string]serveAuthConfig{
		"audiences without salt":    {Audiences: "web"},
		"audiences with short salt": {Audiences: "web", VoterSalt: "fifteen-bytes!!"},
		"blank audiences + salt":    {Audiences: " , ", VoterSalt: testVoterSalt},
		"require without anything":  {RequireVerified: true},
		"require without audiences": {RequireVerified: true, VoterSalt: testVoterSalt},
		"require without salt":      {RequireVerified: true, Audiences: "web"},
		"plain http jwks":           {Audiences: "web", VoterSalt: testVoterSalt, JWKSURL: "http://id.automagik.si/api/auth/jwks"},
	}
	for name, c := range bad {
		if c.Issuer == "" {
			c.Issuer = base.Issuer
		}
		if c.JWKSURL == "" {
			c.JWKSURL = base.JWKSURL
		}
		v, err := newServeIDVerifier(c)
		if err == nil || v != nil {
			t.Fatalf("%s: expected a fail-closed error, got verifier=%v err=%v", name, v, err)
		}
		if c.VoterSalt != "" && strings.Contains(err.Error(), c.VoterSalt) {
			t.Fatalf("%s: error leaks the voter salt: %v", name, err)
		}
	}

	ok := base
	ok.Audiences = " web , cli ,"
	ok.VoterSalt = testVoterSalt
	ok.RequireVerified = true
	v, err = newServeIDVerifier(ok)
	if err != nil || v == nil || v.Issuer() != idauth.DefaultIssuer {
		t.Fatalf("valid config should build a verifier: %v %v", v, err)
	}
}

const testClientSecret = "bff-client-secret-never-echo"

func TestServeOAuthDefaultsFromEnv(t *testing.T) {
	c, err := serveAuthDefaults(envFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientID != "" || c.ClientSecret != "" || c.AuthorizeURL != idauth.DefaultAuthorizeURL ||
		c.TokenURL != idauth.DefaultTokenURL || c.RedirectURI != idauth.DefaultRedirectURI {
		t.Fatalf("unexpected oauth defaults %+v", c)
	}
	c, err = serveAuthDefaults(envFrom(map[string]string{
		"REALISM_BENCH_OIDC_CLIENT_ID":     " realism-bench ",
		"REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret,
		"REALISM_BENCH_OIDC_AUTHORIZE_URL": "https://id.example.test/authorize",
		"REALISM_BENCH_OIDC_TOKEN_URL":     "https://id.example.test/token",
		"REALISM_BENCH_OIDC_REDIRECT_URI":  "http://localhost:4173/api/v1/auth/callback",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientID != "realism-bench" || c.ClientSecret != testClientSecret || c.AuthorizeURL != "https://id.example.test/authorize" ||
		c.TokenURL != "https://id.example.test/token" || c.RedirectURI != "http://localhost:4173/api/v1/auth/callback" {
		t.Fatalf("oauth env not applied: %+v", c)
	}
}

func TestServeOAuthFailsClosed(t *testing.T) {
	base, err := serveAuthDefaults(envFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	build := func(c serveAuthConfig) (*idauth.Verifier, *idauth.OAuthClient, error) {
		v, err := newServeIDVerifier(c)
		if err != nil {
			return nil, nil, err
		}
		oc, err := newServeOAuthClient(c, v)
		return v, oc, err
	}

	// Off by default.
	if v, oc, err := build(base); err != nil || v != nil || oc != nil {
		t.Fatalf("no config must leave everything off: %v %v %v", v, oc, err)
	}

	bad := map[string]func(*serveAuthConfig){
		"client id without secret": func(c *serveAuthConfig) { c.ClientID, c.VoterSalt = "realism-bench", testVoterSalt },
		"secret without client id": func(c *serveAuthConfig) {
			c.ClientSecret, c.Audiences, c.VoterSalt = testClientSecret, "web", testVoterSalt
		},
		"client without salt": func(c *serveAuthConfig) { c.ClientID, c.ClientSecret = "realism-bench", testClientSecret },
		"client with short salt": func(c *serveAuthConfig) {
			c.ClientID, c.ClientSecret, c.VoterSalt = "realism-bench", testClientSecret, "short"
		},
		"audiences missing client id": func(c *serveAuthConfig) {
			c.ClientID, c.ClientSecret, c.VoterSalt, c.Audiences = "realism-bench", testClientSecret, testVoterSalt, "realism-web"
		},
		"plain http token url": func(c *serveAuthConfig) {
			c.ClientID, c.ClientSecret, c.VoterSalt = "realism-bench", testClientSecret, testVoterSalt
			c.TokenURL = "http://id.automagik.si/api/auth/oauth2/token"
		},
		"plain http redirect uri": func(c *serveAuthConfig) {
			c.ClientID, c.ClientSecret, c.VoterSalt = "realism-bench", testClientSecret, testVoterSalt
			c.RedirectURI = "http://realism.automagik.si/api/v1/auth/callback"
		},
	}
	for name, mut := range bad {
		c := base
		mut(&c)
		v, oc, err := build(c)
		if err == nil || oc != nil {
			t.Fatalf("%s: expected fail-closed error, got verifier=%v oauth=%v", name, v, oc)
		}
		if strings.Contains(err.Error(), testClientSecret) || strings.Contains(err.Error(), testVoterSalt) {
			t.Fatalf("%s: error leaks a secret: %v", name, err)
		}
	}

	// Client ID alone becomes the audience.
	c := base
	c.ClientID, c.ClientSecret, c.VoterSalt = "realism-bench", testClientSecret, testVoterSalt
	v, oc, err := build(c)
	if err != nil || v == nil || oc == nil || oc.Verifier() != v {
		t.Fatalf("client id + secret + salt should enable BFF login: %v %v %v", v, oc, err)
	}
	// Explicit audiences that include the client ID are kept.
	c.Audiences = "realism-web, realism-bench"
	if _, oc, err := build(c); err != nil || oc == nil {
		t.Fatalf("audiences including the client id: %v %v", oc, err)
	}
	// A loopback redirect URI is fine for local runs.
	c.RedirectURI = "http://127.0.0.1:4173/api/v1/auth/callback"
	if _, oc, err := build(c); err != nil || oc == nil {
		t.Fatalf("loopback redirect: %v %v", oc, err)
	}
}
