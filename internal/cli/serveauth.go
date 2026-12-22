package cli

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/idauth"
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

	// supplied holds the flag names the operator set, by flag or environment variable, as opposed
	// to values that are built-in defaults.
	supplied map[string]bool
}

// Flag names of the verified-voting configuration.
const (
	flagOIDCIssuer       = "oidc-issuer"
	flagOIDCJWKSURL      = "oidc-jwks-url"
	flagOIDCAudiences    = "oidc-audiences"
	flagVoterSalt        = "voter-salt"
	flagRequireVerified  = "require-verified-votes"
	flagOIDCClientID     = "oidc-client-id"
	flagOIDCClientSecret = "oidc-client-secret"
	flagOIDCAuthorizeURL = "oidc-authorize-url"
	flagOIDCTokenURL     = "oidc-token-url"
	flagOIDCRedirectURI  = "oidc-redirect-uri"
	flagSubmitToken      = "token"
)

// serveBearerFlags configure Bearer token verification; serveOAuthFlags the BFF browser login.
var (
	serveBearerFlags = []string{flagOIDCIssuer, flagOIDCJWKSURL, flagOIDCAudiences, flagVoterSalt, flagRequireVerified}
	serveOAuthFlags  = []string{flagOIDCClientID, flagOIDCClientSecret, flagOIDCAuthorizeURL, flagOIDCTokenURL, flagOIDCRedirectURI}
)

// serveFlags are the `serve` / `view` flags that carry secrets or verified-voting configuration.
// Every flag is registered with a built-in default only, never an environment value, so --help
// and flag errors can never print a secret; environment fallbacks apply after a successful parse.
type serveFlags struct {
	fs *flag.FlagSet

	token                                 *string
	issuer, jwksURL, audiences, voterSalt *string
	clientID, clientSecret                *string
	authorizeURL, tokenURL, redirectURI   *string
	requireVerified                       *bool
}

func registerServeFlags(fs *flag.FlagSet) *serveFlags {
	return &serveFlags{
		fs:    fs,
		token: fs.String(flagSubmitToken, "", "optional bearer token required for POST /api/v1/submissions; prefer env REALISM_BENCH_SUBMIT_TOKEN (or LMARK_SUBMIT_TOKEN)"),

		issuer:          fs.String(flagOIDCIssuer, idauth.DefaultIssuer, "Automagik ID issuer for verified passkey votes (env REALISM_BENCH_OIDC_ISSUER)"),
		jwksURL:         fs.String(flagOIDCJWKSURL, idauth.DefaultJWKSURL, "Automagik ID JWKS URL (env REALISM_BENCH_OIDC_JWKS_URL)"),
		audiences:       fs.String(flagOIDCAudiences, "", "comma-separated OAuth client IDs accepted as token audience; enables verified voting (env REALISM_BENCH_OIDC_AUDIENCES)"),
		voterSalt:       fs.String(flagVoterSalt, "", "secret salt (>= 16 bytes) for per-arena voter hashes; prefer env REALISM_BENCH_VOTER_SALT"),
		requireVerified: fs.Bool(flagRequireVerified, false, "refuse vote submissions without a verified passkey token (env REALISM_BENCH_REQUIRE_VERIFIED_VOTES)"),
		clientID:        fs.String(flagOIDCClientID, "", "confidential OAuth client ID for browser sign-in (BFF login); also the default token audience (env REALISM_BENCH_OIDC_CLIENT_ID)"),
		clientSecret:    fs.String(flagOIDCClientSecret, "", "OAuth client secret (client_secret_basic); prefer env REALISM_BENCH_OIDC_CLIENT_SECRET"),
		authorizeURL:    fs.String(flagOIDCAuthorizeURL, idauth.DefaultAuthorizeURL, "Automagik ID authorization endpoint (env REALISM_BENCH_OIDC_AUTHORIZE_URL)"),
		tokenURL:        fs.String(flagOIDCTokenURL, idauth.DefaultTokenURL, "Automagik ID token endpoint (env REALISM_BENCH_OIDC_TOKEN_URL)"),
		redirectURI:     fs.String(flagOIDCRedirectURI, idauth.DefaultRedirectURI, "registered OAuth redirect URI served by this server (env REALISM_BENCH_OIDC_REDIRECT_URI)"),
	}
}

// resolve applies the environment fallbacks once fs has been parsed and checks that the
// verified-voting configuration is either entirely absent or complete. A flag the operator set
// wins over the environment. An Automagik ID flag passed explicitly with an empty or whitespace
// value is refused, so a blank override can never fall back to anonymous mode; only --token may
// be set empty, to disable an environment token. It never echoes a secret.
func (f *serveFlags) resolve(getenv func(string) string) (submitToken string, auth serveAuthConfig, err error) {
	set := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	if err := checkNoBlankAuthFlags(f.fs, set); err != nil {
		return "", serveAuthConfig{}, err
	}
	supplied := map[string]bool{}

	pick := func(name string, val *string, secret bool, envs ...string) string {
		v, from := *val, set[name]
		for _, env := range envs {
			if from {
				break
			}
			if e := getenv(env); strings.TrimSpace(e) != "" {
				v, from = e, true
			}
		}
		if !secret {
			v = strings.TrimSpace(v)
		}
		if from && strings.TrimSpace(v) != "" {
			supplied[name] = true
		}
		return v
	}

	submitToken = pick(flagSubmitToken, f.token, true, "REALISM_BENCH_SUBMIT_TOKEN", "LMARK_SUBMIT_TOKEN")
	auth = serveAuthConfig{
		Issuer:       pick(flagOIDCIssuer, f.issuer, false, "REALISM_BENCH_OIDC_ISSUER"),
		JWKSURL:      pick(flagOIDCJWKSURL, f.jwksURL, false, "REALISM_BENCH_OIDC_JWKS_URL"),
		Audiences:    pick(flagOIDCAudiences, f.audiences, false, "REALISM_BENCH_OIDC_AUDIENCES"),
		VoterSalt:    pick(flagVoterSalt, f.voterSalt, true, "REALISM_BENCH_VOTER_SALT"),
		ClientID:     pick(flagOIDCClientID, f.clientID, false, "REALISM_BENCH_OIDC_CLIENT_ID"),
		ClientSecret: pick(flagOIDCClientSecret, f.clientSecret, true, "REALISM_BENCH_OIDC_CLIENT_SECRET"),
		AuthorizeURL: pick(flagOIDCAuthorizeURL, f.authorizeURL, false, "REALISM_BENCH_OIDC_AUTHORIZE_URL"),
		TokenURL:     pick(flagOIDCTokenURL, f.tokenURL, false, "REALISM_BENCH_OIDC_TOKEN_URL"),
		RedirectURI:  pick(flagOIDCRedirectURI, f.redirectURI, false, "REALISM_BENCH_OIDC_REDIRECT_URI"),
	}
	auth.RequireVerified = *f.requireVerified
	if set[flagRequireVerified] {
		supplied[flagRequireVerified] = true
	} else if raw := strings.TrimSpace(getenv("REALISM_BENCH_REQUIRE_VERIFIED_VOTES")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return "", serveAuthConfig{}, errors.New("REALISM_BENCH_REQUIRE_VERIFIED_VOTES must be a boolean")
		}
		auth.RequireVerified = b
		supplied[flagRequireVerified] = true
	}
	auth.supplied = supplied
	if err := checkServeAuthComplete(auth); err != nil {
		return "", serveAuthConfig{}, err
	}
	return submitToken, auth, nil
}

// checkNoBlankAuthFlags refuses any Automagik ID string flag in set whose value is empty or only
// whitespace. Boolean flags (--require-verified-votes) are not strings and are skipped. The error
// names the flag only.
func checkNoBlankAuthFlags(fs *flag.FlagSet, set map[string]bool) error {
	for _, name := range slices.Concat(serveBearerFlags, serveOAuthFlags) {
		if !set[name] {
			continue
		}
		fl := fs.Lookup(name)
		if bf, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if strings.TrimSpace(fl.Value.String()) == "" {
			return fmt.Errorf("--%s must not be empty", name)
		}
	}
	return nil
}

// checkServeAuthComplete fails closed on a partial override. With nothing supplied the server
// runs in local, anonymous mode. Bearer-only mode needs --oidc-audiences and --voter-salt (the
// issuer and JWKS URL are optional) and no OAuth flag at all. Any OAuth flag requires the full
// BFF login: --oidc-client-id, --oidc-client-secret and --voter-salt. Anything in between, such
// as only --oidc-jwks-url or only --oidc-token-url, is refused before the server listens. The
// error names flags only, never values.
func checkServeAuthComplete(c serveAuthConfig) error {
	var bearer, oauth []string
	for _, name := range serveBearerFlags {
		if c.supplied[name] {
			bearer = append(bearer, "--"+name)
		}
	}
	for _, name := range serveOAuthFlags {
		if c.supplied[name] {
			oauth = append(oauth, "--"+name)
		}
	}
	if len(bearer) == 0 && len(oauth) == 0 {
		return nil
	}
	required := []string{flagOIDCAudiences, flagVoterSalt}
	mode := "Bearer-only verified voting"
	if len(oauth) > 0 {
		required = []string{flagOIDCClientID, flagOIDCClientSecret, flagVoterSalt}
		mode = "browser sign-in (OAuth BFF)"
	}
	var missing []string
	for _, name := range required {
		if !c.supplied[name] {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to start with a partial Automagik ID configuration: %s set, but %s also needs %s (flag or REALISM_BENCH_* env); unset them all for local anonymous mode",
		strings.Join(append(bearer, oauth...), ", "), mode, strings.Join(missing, ", "))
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

// buildServeAuth builds the passkey verifier and the BFF login client; both are nil in local mode.
func buildServeAuth(c serveAuthConfig) (*idauth.Verifier, *idauth.OAuthClient, error) {
	v, err := newServeIDVerifier(c)
	if err != nil {
		return nil, nil, err
	}
	oc, err := newServeOAuthClient(c, v)
	if err != nil {
		return nil, nil, err
	}
	return v, oc, nil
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
