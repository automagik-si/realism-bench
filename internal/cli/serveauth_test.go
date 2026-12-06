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
