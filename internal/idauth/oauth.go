package idauth

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// Backend-for-frontend (BFF) login: this server is the confidential OAuth 2.0 web client. It runs
// the authorization code flow with S256 PKCE, verifies the returned ID token as a passkey login,
// and keeps the result in a stateless AES-256-GCM sealed HttpOnly cookie that holds no plaintext
// profile data. The client secret never appears in a URL, a cookie, a log line or an error.

const (
	// DefaultAuthorizeURL is the live Automagik ID authorization endpoint.
	DefaultAuthorizeURL = "https://id.automagik.si/api/auth/oauth2/authorize"
	// DefaultTokenURL is the live Automagik ID token endpoint.
	DefaultTokenURL = "https://id.automagik.si/api/auth/oauth2/token"
	// DefaultRedirectURI is the registered callback of the realism-bench web client.
	DefaultRedirectURI = "https://realism.automagik.si/api/v1/auth/callback"
	// DefaultSessionCookieName names the sealed voter session cookie.
	DefaultSessionCookieName = "lmark_voter"
	// DefaultFlowCookieName names the sealed, short-lived login flow cookie.
	DefaultFlowCookieName = "lmark_oauth_flow"
	// DefaultSessionTTL is how long a voter session cookie stays valid.
	DefaultSessionTTL = 12 * time.Hour
	// DefaultFlowTTL is how long a started login may take to reach the callback.
	DefaultFlowTTL = 10 * time.Minute

	// SessionCookiePath scopes the voter session cookie to the API.
	SessionCookiePath = "/api/v1/"
	// FlowCookiePath scopes the login flow cookie to the callback.
	FlowCookiePath = "/api/v1/auth/callback"

	sessionTier    = "public-passkey"
	sessionVersion = 2
	maxArenas      = 16
	maxArenaIDLen  = 64

	sessionKeyLabel = "lmark:oauth-session-key:v1"
	sessionAAD      = "lmark:voter-session:v1"
	flowKeyLabel    = "lmark:oauth-flow-key:v1"
	flowAAD         = "lmark:oauth-flow:v1"

	maxTokenResponseBytes = 64 << 10
	maxSealedBytes        = 4096
	maxReturnToBytes      = 2048
	maxConsumedStates     = 100_000
	tokenExchangeTimeout  = 5 * time.Second
)

// DefaultArenas are the arenas a voter session carries precomputed voter hashes for.
var DefaultArenas = []string{"visual-realism", "natural-voice", "plain-clarity", "live-app-craft"}

var (
	// ErrInvalidSession is returned for a voter session cookie that is malformed, tampered with,
	// sealed for another issuer or expired.
	ErrInvalidSession = errors.New("idauth: invalid voter session")
	// ErrInvalidReturnTo is returned for a return_to that is not an allowlisted URL.
	ErrInvalidReturnTo = errors.New("idauth: return_to is not an allowed url")
)

// CallbackError is a failed OAuth callback. Code is a fixed, value-free identifier that is safe
// to show to the browser; it never carries IdP-supplied text, the code, the state or the secret.
type CallbackError struct {
	Code string
}

func (e *CallbackError) Error() string { return "idauth: oauth callback failed: " + e.Code }

// Is lets errors.Is match the passkey requirement on a "passkey_required" callback failure.
func (e *CallbackError) Is(target error) bool {
	return target == ErrPasskeyRequired && e.Code == "passkey_required"
}

func callbackErr(status int, code string) (int, error) {
	return status, &CallbackError{Code: code}
}

// OAuthConfig configures an OAuthClient.
type OAuthConfig struct {
	// Verifier verifies the returned ID token; its voter salt keys the cookie encryption and its
	// clock and HTTP client are reused. Required.
	Verifier *Verifier
	// ClientID is the confidential web client ID; it must be one of the Verifier's audiences.
	ClientID string
	// ClientSecret authenticates the token request (client_secret_basic). Never logged.
	ClientSecret string

	AuthorizeURL string // defaults to DefaultAuthorizeURL
	TokenURL     string // defaults to DefaultTokenURL
	RedirectURI  string // defaults to DefaultRedirectURI

	SessionTTL     time.Duration // defaults to DefaultSessionTTL
	FlowTTL        time.Duration // defaults to DefaultFlowTTL
	CookieName     string        // defaults to DefaultSessionCookieName
	FlowCookieName string        // defaults to DefaultFlowCookieName

	// Arenas are the arena IDs a session cookie carries voter hashes for; defaults to DefaultArenas.
	// The subject is only known at callback time, so a session can vote only in these arenas.
	Arenas []string

	// AllowedReturnPrefixes are the URLs a login may return to. Defaults to
	// https://realism.automagik.si/ and https://automagik.si/alexandria/. The RedirectURI's own
	// origin is always allowed, so the empty return_to fallback validates.
	AllowedReturnPrefixes []string
}

type returnPrefix struct {
	scheme, host, path string
}

// OAuthClient runs the BFF login flow and verifies voter session cookies. It is safe for
// concurrent use.
type OAuthClient struct {
	verifier       *Verifier
	clientID       string
	clientSecret   string
	authorizeURL   *url.URL
	tokenURL       string
	tokenClient    *http.Client
	arenas         []string
	redirectURI    string
	redirectOrigin string
	secure         bool
	sessionTTL     time.Duration
	flowTTL        time.Duration
	cookieName     string
	flowCookieName string
	prefixes       []returnPrefix
	sessionAEAD    cipher.AEAD
	flowAEAD       cipher.AEAD

	mu       sync.Mutex
	consumed map[[sha256.Size]byte]time.Time // state digest -> flow expiry
}

// NewOAuthClient validates cfg and returns an OAuthClient. It fails closed on a missing verifier,
// client ID or secret, a client ID the verifier does not accept as audience, or an endpoint that
// is neither https nor loopback http. Errors never echo the client secret.
func NewOAuthClient(cfg OAuthConfig) (*OAuthClient, error) {
	if cfg.Verifier == nil {
		return nil, errors.New("idauth: oauth client needs a verifier")
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		return nil, errors.New("idauth: oauth client id is required")
	}
	if cfg.ClientSecret == "" {
		return nil, errors.New("idauth: oauth client secret is required")
	}
	if !cfg.Verifier.audiences[clientID] {
		return nil, errors.New("idauth: oauth client id must be one of the verifier audiences")
	}
	authorize, err := endpointURL("authorize url", cfg.AuthorizeURL, DefaultAuthorizeURL)
	if err != nil {
		return nil, err
	}
	token, err := endpointURL("token url", cfg.TokenURL, DefaultTokenURL)
	if err != nil {
		return nil, err
	}
	redirect, err := endpointURL("redirect uri", cfg.RedirectURI, DefaultRedirectURI)
	if err != nil {
		return nil, err
	}
	if redirect.Path != FlowCookiePath || redirect.RawQuery != "" {
		// The flow cookie is scoped to this path, so any other callback would never see it.
		return nil, errors.New("idauth: redirect uri path must be " + FlowCookiePath)
	}
	c := &OAuthClient{
		verifier:       cfg.Verifier,
		clientID:       clientID,
		clientSecret:   cfg.ClientSecret,
		authorizeURL:   authorize,
		tokenURL:       token.String(),
		redirectURI:    redirect.String(),
		redirectOrigin: redirect.Scheme + "://" + redirect.Host,
		secure:         redirect.Scheme == "https",
		sessionTTL:     cfg.SessionTTL,
		flowTTL:        cfg.FlowTTL,
		cookieName:     strings.TrimSpace(cfg.CookieName),
		flowCookieName: strings.TrimSpace(cfg.FlowCookieName),
		consumed:       map[[sha256.Size]byte]time.Time{},
	}
	if c.sessionTTL <= 0 {
		c.sessionTTL = DefaultSessionTTL
	}
	if c.flowTTL <= 0 {
		c.flowTTL = DefaultFlowTTL
	}
	if c.cookieName == "" {
		c.cookieName = DefaultSessionCookieName
	}
	if c.flowCookieName == "" {
		c.flowCookieName = DefaultFlowCookieName
	}
	if c.cookieName == c.flowCookieName {
		return nil, errors.New("idauth: session and flow cookie names must differ")
	}
	for _, name := range []string{c.cookieName, c.flowCookieName} {
		if !validCookieName(name) {
			return nil, errors.New("idauth: invalid cookie name")
		}
	}
	if c.arenas, err = checkArenas(cfg.Arenas); err != nil {
		return nil, err
	}
	c.tokenClient = tokenHTTPClient(cfg.Verifier.client)
	prefixes := cfg.AllowedReturnPrefixes
	if len(prefixes) == 0 {
		prefixes = []string{"https://realism.automagik.si/", "https://automagik.si/alexandria/"}
	}
	prefixes = append(append([]string{}, prefixes...), c.redirectOrigin+"/")
	for _, raw := range prefixes {
		p, err := parseReturnPrefix(raw)
		if err != nil {
			return nil, err
		}
		c.prefixes = append(c.prefixes, p)
	}
	if c.sessionAEAD, err = deriveAEAD(cfg.Verifier.salt, sessionKeyLabel); err != nil {
		return nil, err
	}
	if c.flowAEAD, err = deriveAEAD(cfg.Verifier.salt, flowKeyLabel); err != nil {
		return nil, err
	}
	return c, nil
}

// checkArenas validates the configured arena IDs, defaulting to DefaultArenas.
func checkArenas(list []string) ([]string, error) {
	if len(list) == 0 {
		list = DefaultArenas
	}
	if len(list) > maxArenas {
		return nil, fmt.Errorf("idauth: at most %d arenas", maxArenas)
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, a := range list {
		if len(a) == 0 || len(a) > maxArenaIDLen || !validCookieName(a) || seen[a] {
			return nil, errors.New("idauth: arena ids must be unique, non-empty [A-Za-z0-9_-] names of at most 64 bytes")
		}
		seen[a] = true
		out = append(out, a)
	}
	return out, nil
}

// tokenHTTPClient builds the token endpoint client: it reuses base's transport, times out after
// tokenExchangeTimeout, has no cookie jar and never follows a redirect, so the client secret and
// the authorization code are only ever sent to the configured token URL.
func tokenHTTPClient(base *http.Client) *http.Client {
	c := &http.Client{
		Timeout:       tokenExchangeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if base != nil {
		c.Transport = base.Transport
	}
	return c
}

// Verifier returns the verifier the client checks ID tokens with.
func (c *OAuthClient) Verifier() *Verifier { return c.verifier }

// CookieName returns the voter session cookie name.
func (c *OAuthClient) CookieName() string { return c.cookieName }

func endpointURL(what, raw, def string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = def
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("idauth: %s must be an absolute https url", what)
	}
	switch {
	case u.Scheme == "https":
		return u, nil
	case u.Scheme == "http" && isLoopbackHost(u.Hostname()):
		return u, nil
	}
	return nil, fmt.Errorf("idauth: %s must use https (http only for localhost)", what)
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func validCookieName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func parseReturnPrefix(raw string) (returnPrefix, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
		return returnPrefix{}, errors.New("idauth: allowed return prefixes must be absolute http(s) urls with a path")
	}
	return returnPrefix{scheme: u.Scheme, host: strings.ToLower(u.Host), path: u.Path}, nil
}

func (p returnPrefix) matches(scheme, host, pth string) bool {
	if scheme != p.scheme || host != p.host {
		return false
	}
	return pth == p.path || strings.HasPrefix(pth, strings.TrimSuffix(p.path, "/")+"/")
}

// ValidateReturnTo returns raw as a normalized absolute URL when it is under an allowed prefix.
// An empty raw yields the RedirectURI's origin followed by "/"; a path starting with a single "/"
// is resolved against that origin. Control characters, backslashes, userinfo, non-http(s)
// schemes, protocol-relative URLs, dot segments and any URL outside the allowlist are rejected.
func (c *OAuthClient) ValidateReturnTo(raw string) (string, error) {
	if raw == "" {
		return c.redirectOrigin + "/", nil
	}
	if len(raw) > maxReturnToBytes || strings.Contains(raw, "..") || strings.ContainsRune(raw, '\\') {
		return "", ErrInvalidReturnTo
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", ErrInvalidReturnTo
		}
	}
	if strings.HasPrefix(raw, "//") {
		return "", ErrInvalidReturnTo
	}
	if strings.HasPrefix(raw, "/") {
		raw = c.redirectOrigin + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", ErrInvalidReturnTo
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", ErrInvalidReturnTo
	}
	if u.Path == "" {
		u.Path = "/"
	}
	if !strings.HasPrefix(u.Path, "/") || hasEncodedSeparatorOrDot(u.EscapedPath()) {
		return "", ErrInvalidReturnTo
	}
	cleaned := path.Clean(u.Path)
	if strings.HasSuffix(u.Path, "/") && cleaned != "/" {
		cleaned += "/"
	}
	if cleaned != u.Path {
		return "", ErrInvalidReturnTo
	}
	host := strings.ToLower(u.Host)
	for _, p := range c.prefixes {
		if !p.matches(scheme, host, u.Path) {
			continue
		}
		// Emit the URL rebuilt from the checked components: the path is re-encoded from the
		// decoded u.Path, so the redirect can never carry a different path than the one checked.
		out := (&url.URL{Scheme: scheme, Host: host, Path: u.Path, RawQuery: u.RawQuery, Fragment: u.Fragment}).String()
		back, err := url.Parse(out)
		if err != nil || back.Path != u.Path || back.Host != host || back.Scheme != scheme {
			return "", ErrInvalidReturnTo
		}
		return out, nil
	}
	return "", ErrInvalidReturnTo
}

// hasEncodedSeparatorOrDot reports a percent-encoded '/', '\' or '.' in an escaped path.
func hasEncodedSeparatorOrDot(escaped string) bool {
	for i := 0; i+2 < len(escaped); i++ {
		if escaped[i] != '%' {
			continue
		}
		switch strings.ToLower(escaped[i+1 : i+3]) {
		case "2f", "5c", "2e":
			return true
		}
	}
	return false
}

// --- Sealing ---

func deriveAEAD(salt []byte, label string) (cipher.AEAD, error) {
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(label))
	block, err := aes.NewCipher(m.Sum(nil))
	if err != nil {
		return nil, errors.New("idauth: cannot derive cookie key")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("idauth: cannot derive cookie key")
	}
	return aead, nil
}

func seal(aead cipher.AEAD, aad string, v any) (string, error) {
	pt, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, pt, []byte(aad))), nil
}

func unseal(aead cipher.AEAD, aad, sealed string, out any) error {
	if len(sealed) > maxSealedBytes {
		return errors.New("sealed value too large")
	}
	b, err := decodeSegment(sealed)
	if err != nil || len(b) < aead.NonceSize()+aead.Overhead() {
		return errors.New("malformed sealed value")
	}
	pt, err := aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], []byte(aad))
	if err != nil {
		return errors.New("sealed value authentication failed")
	}
	dec := json.NewDecoder(bytes.NewReader(pt))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.More() {
		return errors.New("malformed sealed payload")
	}
	return nil
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

type flowPayload struct {
	V            int    `json:"v"`
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	ReturnTo     string `json:"return_to"`
	Exp          int64  `json:"exp"`
}

// sessionPayload is the sealed voter session. It never holds the subject: only the per-arena
// voter hashes computed from it at callback time, bound to the issuer and the OAuth client ID.
type sessionPayload struct {
	V      int               `json:"v"`
	CID    string            `json:"cid"`
	Iss    string            `json:"iss"`
	Tier   string            `json:"tier"`
	Hashes map[string]string `json:"hashes"`
	Iat    int64             `json:"iat"`
	Exp    int64             `json:"exp"`
}

// VerifiedSession is a valid voter session cookie. It carries no subject, only the voter hashes
// precomputed for the configured arenas.
type VerifiedSession struct {
	Issuer    string
	ClientID  string
	Tier      string
	ExpiresAt time.Time
	hashes    map[string]string
}

// VoterHash returns the session's voter hash for arenaID, byte-for-byte equal to
// Verifier.VoterHash(arenaID, identity) for the identity that signed in. ok is false for an
// arena the session was not sealed for.
func (s VerifiedSession) VoterHash(arenaID string) (string, bool) {
	h, ok := s.hashes[arenaID]
	return h, ok && h != ""
}

func (c *OAuthClient) cookie(name, value, path string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   c.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

// ClearFlowCookie returns a cookie that deletes the login flow cookie.
func (c *OAuthClient) ClearFlowCookie() *http.Cookie {
	return c.cookie(c.flowCookieName, "", FlowCookiePath, -1)
}

// ClearSessionCookie returns a cookie that deletes the voter session cookie.
func (c *OAuthClient) ClearSessionCookie() *http.Cookie {
	return c.cookie(c.cookieName, "", SessionCookiePath, -1)
}

// --- Login ---

// StartLogin validates returnTo and begins an authorization code + S256 PKCE login. It returns
// the IdP authorization URL to redirect to and the sealed flow cookie that the callback needs.
func (c *OAuthClient) StartLogin(returnTo string) (string, *http.Cookie, error) {
	ret, err := c.ValidateReturnTo(returnTo)
	if err != nil {
		return "", nil, err
	}
	state, err := randomToken()
	if err != nil {
		return "", nil, err
	}
	nonce, err := randomToken()
	if err != nil {
		return "", nil, err
	}
	verifier, err := randomToken()
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	sealed, err := seal(c.flowAEAD, flowAAD, flowPayload{
		V: 1, State: state, Nonce: nonce, CodeVerifier: verifier, ReturnTo: ret,
		Exp: c.verifier.now().Add(c.flowTTL).Unix(),
	})
	if err != nil {
		return "", nil, err
	}
	u := *c.authorizeURL
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", c.redirectURI)
	q.Set("scope", "openid")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), c.cookie(c.flowCookieName, sealed, FlowCookiePath, int(c.flowTTL.Seconds())), nil
}

// idpErrorCodes are the OAuth/OIDC authorization error codes reported back verbatim; any other
// value collapses to "idp_error" so attacker-chosen text is never reflected.
var idpErrorCodes = map[string]bool{
	"access_denied": true, "invalid_request": true, "unauthorized_client": true,
	"unsupported_response_type": true, "invalid_scope": true, "server_error": true,
	"temporarily_unavailable": true, "login_required": true, "interaction_required": true,
	"consent_required": true, "account_selection_required": true,
}

// CompleteCallback finishes a login on the redirect URI. It always returns a cookie that clears
// the flow cookie. On success it returns the validated return URL and the sealed voter session
// cookie; on failure it returns the HTTP status to answer with and a *CallbackError whose Code is
// safe to show. A callback is accepted once: a replayed state fails with 401.
func (c *OAuthClient) CompleteCallback(ctx context.Context, r *http.Request) (returnTo string, sessionCookie *http.Cookie, clearFlowCookie *http.Cookie, statusCode int, err error) {
	clearFlowCookie = c.ClearFlowCookie()
	statusCode, err = c.completeCallback(ctx, r, &returnTo, &sessionCookie)
	if err != nil {
		return "", nil, clearFlowCookie, statusCode, err
	}
	return returnTo, sessionCookie, clearFlowCookie, http.StatusOK, nil
}

func (c *OAuthClient) completeCallback(ctx context.Context, r *http.Request, returnTo *string, session **http.Cookie) (int, error) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		if !idpErrorCodes[e] {
			e = "idp_error"
		}
		return callbackErr(http.StatusUnauthorized, e)
	}
	flowValue, present, err := singleCookie(r, c.flowCookieName)
	if !present {
		return callbackErr(http.StatusUnauthorized, "missing_login_flow")
	}
	var flow flowPayload
	if err != nil || unseal(c.flowAEAD, flowAAD, flowValue, &flow) != nil || flow.V != 1 || flow.State == "" ||
		flow.Nonce == "" || flow.CodeVerifier == "" {
		return callbackErr(http.StatusUnauthorized, "invalid_login_flow")
	}
	now := c.verifier.now()
	exp := time.Unix(flow.Exp, 0)
	if !exp.After(now) {
		return callbackErr(http.StatusUnauthorized, "login_flow_expired")
	}
	state := q.Get("state")
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(flow.State)) != 1 {
		return callbackErr(http.StatusUnauthorized, "invalid_state")
	}
	code := q.Get("code")
	if code == "" {
		return callbackErr(http.StatusBadRequest, "missing_code")
	}
	if status, err := c.consumeState(flow.State, exp, now); err != nil {
		return status, err
	}
	ret, err := c.ValidateReturnTo(flow.ReturnTo)
	if err != nil {
		return callbackErr(http.StatusBadRequest, "invalid_return_to")
	}
	idToken, status, err := c.exchangeCode(ctx, code, flow.CodeVerifier)
	if err != nil {
		return status, err
	}
	id, err := c.verifier.verify(ctx, idToken, c.clientID)
	if errors.Is(err, ErrPasskeyRequired) {
		return callbackErr(http.StatusForbidden, "passkey_required")
	}
	if err != nil {
		return callbackErr(http.StatusUnauthorized, "invalid_id_token")
	}
	if id.Nonce == "" || subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(flow.Nonce)) != 1 {
		return callbackErr(http.StatusUnauthorized, "invalid_nonce")
	}
	hashes := make(map[string]string, len(c.arenas))
	for _, arena := range c.arenas {
		hashes[arena] = c.verifier.VoterHash(arena, id)
	}
	sealed, err := seal(c.sessionAEAD, sessionAAD, sessionPayload{
		V: sessionVersion, CID: c.clientID, Iss: id.Issuer, Tier: sessionTier, Hashes: hashes,
		Iat: now.Unix(), Exp: now.Add(c.sessionTTL).Unix(),
	})
	if err != nil {
		return callbackErr(http.StatusInternalServerError, "session_unavailable")
	}
	*returnTo = ret
	*session = c.cookie(c.cookieName, sealed, SessionCookiePath, int(c.sessionTTL.Seconds()))
	return http.StatusOK, nil
}

// consumeState records state as used until its flow expires. A state seen before fails with
// 401; when the bounded set is full of unexpired states the callback fails closed with 503.
func (c *OAuthClient) consumeState(state string, exp, now time.Time) (int, error) {
	key := sha256.Sum256([]byte(state))
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, seen := c.consumed[key]; seen {
		return callbackErr(http.StatusUnauthorized, "replayed_state")
	}
	if len(c.consumed) >= maxConsumedStates/2 {
		for k, e := range c.consumed {
			if !e.After(now) {
				delete(c.consumed, k)
			}
		}
	}
	if len(c.consumed) >= maxConsumedStates {
		return callbackErr(http.StatusServiceUnavailable, "login_busy")
	}
	c.consumed[key] = exp
	return http.StatusOK, nil
}

// exchangeCode redeems code at the token endpoint with client_secret_basic and the PKCE verifier
// and returns the ID token.
func (c *OAuthClient) exchangeCode(ctx context.Context, code, codeVerifier string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenExchangeTimeout)
	defer cancel()
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.redirectURI},
		"code_verifier": {codeVerifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		st, e := callbackErr(http.StatusBadGateway, "token_exchange_failed")
		return "", st, e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// client_secret_basic: RFC 6749 section 2.3.1 form-encodes the ID and secret before Basic auth.
	req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))
	resp, err := c.tokenClient.Do(req)
	if err != nil {
		st, e := callbackErr(http.StatusBadGateway, "token_exchange_failed")
		return "", st, e
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// A redirect is never followed: that would resend the code (and, on a same-host
		// redirect, the Basic credentials) to a URL nobody configured.
		st, e := callbackErr(http.StatusBadGateway, "idp_unavailable")
		return "", st, e
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes+1))
	if err != nil || len(body) > maxTokenResponseBytes {
		st, e := callbackErr(http.StatusBadGateway, "token_exchange_failed")
		return "", st, e
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		st, e := callbackErr(http.StatusUnauthorized, "invalid_grant")
		return "", st, e
	default:
		st, e := callbackErr(http.StatusBadGateway, "token_exchange_failed")
		return "", st, e
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if json.Unmarshal(body, &tok) != nil || tok.IDToken == "" {
		st, e := callbackErr(http.StatusBadGateway, "missing_id_token")
		return "", st, e
	}
	return tok.IDToken, http.StatusOK, nil
}

// --- Session ---

// VerifySessionCookie reads the voter session cookie from the raw Cookie headers. present is
// false (with a nil error) only when no cookie of that name is sent at all. A cookie sent more
// than once, with an empty, quoted or otherwise malformed value, or one that is tampered with,
// sealed for another issuer, client ID or tier, or expired yields present=true and an
// ErrInvalidSession error: a bad session is never mistaken for an absent one.
func (c *OAuthClient) VerifySessionCookie(r *http.Request) (session VerifiedSession, present bool, err error) {
	value, present, err := singleCookie(r, c.cookieName)
	if !present {
		return VerifiedSession{}, false, nil
	}
	if err != nil {
		return VerifiedSession{}, true, err
	}
	var p sessionPayload
	if unseal(c.sessionAEAD, sessionAAD, value, &p) != nil {
		return VerifiedSession{}, true, fmt.Errorf("%w: malformed or tampered", ErrInvalidSession)
	}
	if p.V != sessionVersion || p.Tier != sessionTier || p.Iss != c.verifier.issuer ||
		subtle.ConstantTimeCompare([]byte(p.CID), []byte(c.clientID)) != 1 || len(p.Hashes) == 0 {
		return VerifiedSession{}, true, fmt.Errorf("%w: out of policy", ErrInvalidSession)
	}
	for arena, h := range p.Hashes {
		if arena == "" || len(h) != sha256.Size*2 {
			return VerifiedSession{}, true, fmt.Errorf("%w: out of policy", ErrInvalidSession)
		}
	}
	exp := time.Unix(p.Exp, 0)
	if !exp.After(c.verifier.now()) {
		return VerifiedSession{}, true, fmt.Errorf("%w: expired", ErrInvalidSession)
	}
	return VerifiedSession{
		Issuer:    p.Iss,
		ClientID:  p.CID,
		Tier:      p.Tier,
		ExpiresAt: exp,
		hashes:    p.Hashes,
	}, true, nil
}

// singleCookie finds the cookie called name in the raw Cookie headers. Unlike r.Cookie it neither
// skips values of invalid syntax nor hides a duplicate name. present is false only when no pair
// carries the name. A name sent more than once is ambiguous, and a value that is empty, quoted,
// holds whitespace or is not base64url is malformed; both return present=true and an error.
func singleCookie(r *http.Request, name string) (value string, present bool, err error) {
	count := 0
	for _, line := range r.Header.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			part = strings.Trim(part, " \t")
			if part == "" {
				continue
			}
			n, v, hasEq := strings.Cut(part, "=")
			if strings.Trim(n, " \t") != name {
				continue
			}
			count++
			if !hasEq {
				v = ""
			}
			value = v
		}
	}
	switch {
	case count == 0:
		return "", false, nil
	case count > 1:
		return "", true, fmt.Errorf("%w: ambiguous duplicate cookie", ErrInvalidSession)
	case !validSealedValue(value):
		return "", true, fmt.Errorf("%w: malformed cookie", ErrInvalidSession)
	}
	return value, true, nil
}

// validSealedValue reports whether v is a non-empty, bounded base64url string, the only shape a
// sealed cookie value ever has.
func validSealedValue(v string) bool {
	if v == "" || len(v) > maxSealedBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if !(b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}
