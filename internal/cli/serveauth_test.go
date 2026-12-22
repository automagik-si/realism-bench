package cli

import (
	"flag"
	"io"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/idauth"
)

const testVoterSalt = "a-sufficiently-long-voter-salt"

// resolveServe parses args with the real serve flag set and resolves it against env.
func resolveServe(t *testing.T, args []string, env map[string]string) (string, serveAuthConfig, error) {
	t.Helper()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sf := registerServeFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return sf.resolve(envFrom(env))
}

func mustResolve(t *testing.T, args []string, env map[string]string) (string, serveAuthConfig) {
	t.Helper()
	tok, c, err := resolveServe(t, args, env)
	if err != nil {
		t.Fatalf("resolve %v %v: %v", args, env, err)
	}
	return tok, c
}

func TestServeAuthDefaultsFromEnv(t *testing.T) {
	_, c := mustResolve(t, nil, nil)
	if c.Issuer != idauth.DefaultIssuer || c.JWKSURL != idauth.DefaultJWKSURL || c.Audiences != "" || c.VoterSalt != "" || c.RequireVerified || len(c.supplied) != 0 {
		t.Fatalf("unexpected defaults %+v", c)
	}
	env := map[string]string{
		"REALISM_BENCH_OIDC_ISSUER":            "https://id.example.test/api/auth",
		"REALISM_BENCH_OIDC_JWKS_URL":          "https://id.example.test/api/auth/jwks",
		"REALISM_BENCH_OIDC_AUDIENCES":         "web, cli",
		"REALISM_BENCH_VOTER_SALT":             testVoterSalt,
		"REALISM_BENCH_REQUIRE_VERIFIED_VOTES": "true",
	}
	_, c = mustResolve(t, nil, env)
	if c.Issuer != "https://id.example.test/api/auth" || c.JWKSURL != "https://id.example.test/api/auth/jwks" ||
		c.Audiences != "web, cli" || c.VoterSalt != testVoterSalt || !c.RequireVerified {
		t.Fatalf("env not applied: %+v", c)
	}
	// Flags win over the environment, even when set to an empty value.
	_, c = mustResolve(t, []string{"--oidc-audiences", "flag-aud", "--voter-salt", "flag-salt-0123456789", "--require-verified-votes=false"}, env)
	if c.Audiences != "flag-aud" || c.VoterSalt != "flag-salt-0123456789" || c.RequireVerified {
		t.Fatalf("flags must override env: %+v", c)
	}
	if _, _, err := resolveServe(t, nil, map[string]string{"REALISM_BENCH_REQUIRE_VERIFIED_VOTES": "maybe"}); err == nil {
		t.Fatal("a non-boolean REALISM_BENCH_REQUIRE_VERIFIED_VOTES must be rejected")
	}
}

func TestServeSubmitTokenResolvedAfterParse(t *testing.T) {
	if tok, _ := mustResolve(t, nil, nil); tok != "" {
		t.Fatalf("no token by default, got %q", tok)
	}
	if tok, _ := mustResolve(t, nil, map[string]string{"LMARK_SUBMIT_TOKEN": "lmark-tok"}); tok != "lmark-tok" {
		t.Fatalf("LMARK_SUBMIT_TOKEN fallback: %q", tok)
	}
	both := map[string]string{"REALISM_BENCH_SUBMIT_TOKEN": "rb-tok", "LMARK_SUBMIT_TOKEN": "lmark-tok"}
	if tok, _ := mustResolve(t, nil, both); tok != "rb-tok" {
		t.Fatalf("REALISM_BENCH_SUBMIT_TOKEN wins: %q", tok)
	}
	if tok, _ := mustResolve(t, []string{"--token", "flag-tok"}, both); tok != "flag-tok" {
		t.Fatalf("--token wins: %q", tok)
	}
	if tok, _ := mustResolve(t, []string{"--token="}, both); tok != "" {
		t.Fatalf("an explicit empty --token disables the env token: %q", tok)
	}
}

func TestServeFlagDefaultsHoldNoSecrets(t *testing.T) {
	for k, v := range map[string]string{
		"REALISM_BENCH_VOTER_SALT":         testVoterSalt,
		"REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret,
		"REALISM_BENCH_SUBMIT_TOKEN":       "submit-token-never-echo",
		"LMARK_SUBMIT_TOKEN":               "lmark-token-never-echo",
	} {
		t.Setenv(k, v)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	registerServeFlags(fs)
	for _, name := range []string{flagSubmitToken, flagVoterSalt, flagOIDCClientSecret} {
		if f := fs.Lookup(name); f == nil || f.DefValue != "" {
			t.Fatalf("--%s must be registered with an empty default, got %+v", name, f)
		}
	}
	var buf strings.Builder
	fs.SetOutput(&buf)
	fs.PrintDefaults()
	for _, secret := range []string{testVoterSalt, testClientSecret, "submit-token-never-echo", "lmark-token-never-echo"} {
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("flag usage leaks %q", secret)
		}
	}
}

func TestServeAuthPartialOverridesFailClosed(t *testing.T) {
	secrets := []string{testVoterSalt, testClientSecret}
	partial := map[string]struct {
		args []string
		env  map[string]string
	}{
		"only --oidc-jwks-url":         {args: []string{"--oidc-jwks-url", "https://id.example.test/jwks"}},
		"only jwks env":                {env: map[string]string{"REALISM_BENCH_OIDC_JWKS_URL": "https://id.example.test/jwks"}},
		"only --oidc-issuer":           {args: []string{"--oidc-issuer", "https://id.example.test/api/auth"}},
		"issuer equal to default":      {args: []string{"--oidc-issuer", idauth.DefaultIssuer}},
		"issuer env equal to default":  {env: map[string]string{"REALISM_BENCH_OIDC_ISSUER": idauth.DefaultIssuer}},
		"only --oidc-token-url":        {args: []string{"--oidc-token-url", "https://id.example.test/token"}},
		"only --oidc-redirect-uri":     {args: []string{"--oidc-redirect-uri", "http://localhost:4173/api/v1/auth/callback"}},
		"only --oidc-authorize-url":    {args: []string{"--oidc-authorize-url", "https://id.example.test/authorize"}},
		"only authorize env":           {env: map[string]string{"REALISM_BENCH_OIDC_AUTHORIZE_URL": "https://id.example.test/authorize"}},
		"only --oidc-audiences":        {args: []string{"--oidc-audiences", "web"}},
		"only --voter-salt":            {args: []string{"--voter-salt", testVoterSalt}},
		"only salt env":                {env: map[string]string{"REALISM_BENCH_VOTER_SALT": testVoterSalt}},
		"only --oidc-client-id":        {args: []string{"--oidc-client-id", "realism-bench"}},
		"only --oidc-client-secret":    {args: []string{"--oidc-client-secret", testClientSecret}},
		"only client secret env":       {env: map[string]string{"REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret}},
		"only --require-verified":      {args: []string{"--require-verified-votes"}},
		"only require env false":       {env: map[string]string{"REALISM_BENCH_REQUIRE_VERIFIED_VOTES": "false"}},
		"bearer complete + token url":  {args: []string{"--oidc-audiences", "web", "--voter-salt", testVoterSalt, "--oidc-token-url", "https://id.example.test/token"}},
		"bearer complete + secret":     {args: []string{"--oidc-audiences", "web", "--voter-salt", testVoterSalt, "--oidc-client-secret", testClientSecret}},
		"client id + secret, no salt":  {args: []string{"--oidc-client-id", "realism-bench", "--oidc-client-secret", testClientSecret}},
		"client id + salt, no secret":  {args: []string{"--oidc-client-id", "realism-bench", "--voter-salt", testVoterSalt}},
		"jwks + salt, no audiences":    {args: []string{"--oidc-jwks-url", "https://id.example.test/jwks", "--voter-salt", testVoterSalt}},
		"issuer + audiences, no salt":  {args: []string{"--oidc-issuer", "https://id.example.test/api/auth", "--oidc-audiences", "web"}},
		"redirect + secret env no cid": {args: []string{"--oidc-redirect-uri", "http://localhost:4173/api/v1/auth/callback"}, env: map[string]string{"REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret, "REALISM_BENCH_VOTER_SALT": testVoterSalt}},
	}
	for name, tc := range partial {
		_, c, err := resolveServe(t, tc.args, tc.env)
		if err == nil {
			t.Fatalf("%s: partial configuration must fail closed, resolved %+v", name, c)
		}
		if !strings.Contains(err.Error(), "partial") {
			t.Fatalf("%s: unclear error %v", name, err)
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("%s: error leaks a secret: %v", name, err)
			}
		}
	}

	// Complete configurations still build.
	_, c := mustResolve(t, nil, nil)
	if v, oc, err := buildServeAuth(c); err != nil || v != nil || oc != nil {
		t.Fatalf("unconfigured must be local anonymous mode: %v %v %v", v, oc, err)
	}
	for name, tc := range map[string]struct {
		args  []string
		env   map[string]string
		oauth bool
	}{
		"bearer-only":           {args: []string{"--oidc-audiences", "web", "--voter-salt", testVoterSalt}},
		"bearer-only env":       {env: map[string]string{"REALISM_BENCH_OIDC_AUDIENCES": "web", "REALISM_BENCH_VOTER_SALT": testVoterSalt}},
		"bearer-only overrides": {args: []string{"--oidc-issuer", "https://id.example.test/api/auth", "--oidc-jwks-url", "https://id.example.test/jwks", "--oidc-audiences", "web", "--voter-salt", testVoterSalt, "--require-verified-votes"}},
		"bff":                   {args: []string{"--oidc-client-id", "realism-bench", "--oidc-client-secret", testClientSecret, "--voter-salt", testVoterSalt}, oauth: true},
		"bff env + endpoints": {env: map[string]string{
			"REALISM_BENCH_OIDC_CLIENT_ID": "realism-bench", "REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret, "REALISM_BENCH_VOTER_SALT": testVoterSalt,
			"REALISM_BENCH_OIDC_AUTHORIZE_URL": "https://id.example.test/authorize", "REALISM_BENCH_OIDC_TOKEN_URL": "https://id.example.test/token",
			"REALISM_BENCH_OIDC_REDIRECT_URI": "http://localhost:4173/api/v1/auth/callback",
		}, oauth: true},
	} {
		_, c := mustResolve(t, tc.args, tc.env)
		v, oc, err := buildServeAuth(c)
		if err != nil || v == nil || (oc != nil) != tc.oauth {
			t.Fatalf("%s: want verifier (oauth=%v), got %v %v %v", name, tc.oauth, v, oc, err)
		}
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
	_, c := mustResolve(t, nil, nil)
	if c.ClientID != "" || c.ClientSecret != "" || c.AuthorizeURL != idauth.DefaultAuthorizeURL ||
		c.TokenURL != idauth.DefaultTokenURL || c.RedirectURI != idauth.DefaultRedirectURI {
		t.Fatalf("unexpected oauth defaults %+v", c)
	}
	_, c = mustResolve(t, nil, map[string]string{
		"REALISM_BENCH_OIDC_CLIENT_ID":     " realism-bench ",
		"REALISM_BENCH_OIDC_CLIENT_SECRET": testClientSecret,
		"REALISM_BENCH_VOTER_SALT":         testVoterSalt,
		"REALISM_BENCH_OIDC_AUTHORIZE_URL": "https://id.example.test/authorize",
		"REALISM_BENCH_OIDC_TOKEN_URL":     "https://id.example.test/token",
		"REALISM_BENCH_OIDC_REDIRECT_URI":  "http://localhost:4173/api/v1/auth/callback",
	})
	if c.ClientID != "realism-bench" || c.ClientSecret != testClientSecret || c.AuthorizeURL != "https://id.example.test/authorize" ||
		c.TokenURL != "https://id.example.test/token" || c.RedirectURI != "http://localhost:4173/api/v1/auth/callback" {
		t.Fatalf("oauth env not applied: %+v", c)
	}
}

func TestServeOAuthFailsClosed(t *testing.T) {
	_, base := mustResolve(t, nil, nil)
	build := buildServeAuth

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

// An Automagik ID flag passed explicitly as empty or whitespace is refused before listening; it
// must never resolve to local anonymous mode (vote_tier=all). The error names the flag only.
func TestServeExplicitBlankAuthFlagsRejected(t *testing.T) {
	names := []string{
		flagOIDCIssuer, flagOIDCJWKSURL, flagOIDCAudiences, flagVoterSalt,
		flagOIDCClientID, flagOIDCClientSecret, flagOIDCAuthorizeURL, flagOIDCTokenURL, flagOIDCRedirectURI,
	}
	complete := []string{"--oidc-client-id", "realism-bench", "--oidc-client-secret", testClientSecret, "--voter-salt", testVoterSalt}
	for _, name := range names {
		for _, blank := range []string{"", "   ", "\t"} {
			for label, args := range map[string][]string{
				"alone":             {"--" + name + "=" + blank},
				"separate arg":      {"--" + name, blank},
				"with complete bff": append(append([]string{}, complete...), "--"+name+"="+blank),
			} {
				_, c, err := resolveServe(t, args, nil)
				want := "--" + name + " must not be empty"
				if err == nil || err.Error() != want {
					t.Fatalf("--%s=%q (%s): want %q, got err=%v config=%+v", name, blank, label, want, err, c)
				}
			}
		}
	}
	// A blank flag wins over a valid environment value; it is still refused.
	if _, _, err := resolveServe(t, []string{"--oidc-jwks-url="}, map[string]string{"REALISM_BENCH_OIDC_JWKS_URL": "https://id.example.test/jwks"}); err == nil {
		t.Fatal("blank --oidc-jwks-url over env must be refused")
	}
	// --token may still be set empty to disable an environment token.
	if tok, c := mustResolve(t, []string{"--token="}, map[string]string{"REALISM_BENCH_SUBMIT_TOKEN": "rb-tok"}); tok != "" || len(c.supplied) != 0 {
		t.Fatalf("empty --token must stay allowed: %q %+v", tok, c)
	}
	// No auth settings at all is still local anonymous mode.
	_, c := mustResolve(t, nil, nil)
	if v, oc, err := buildServeAuth(c); err != nil || v != nil || oc != nil {
		t.Fatalf("unconfigured must be local anonymous mode: %v %v %v", v, oc, err)
	}
}
