// Package idauth verifies Automagik ID OIDC ID tokens for passkey-backed human judging.
//
// Only EdDSA (Ed25519) tokens published through the issuer's JWKS are accepted, and only when the
// token's amr claim proves a WebAuthn (passkey) login. A verified identity is never stored or shown
// as is: callers derive a per-arena salted voter hash with Verifier.VoterHash.
//
// Errors never carry the raw token, the subject or the voter salt.
package idauth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultIssuer is the live Automagik ID issuer.
	DefaultIssuer = "https://id.automagik.si/api/auth"
	// DefaultJWKSURL is the live Automagik ID JWKS endpoint.
	DefaultJWKSURL = "https://id.automagik.si/api/auth/jwks"

	// MinVoterSaltBytes is the shortest voter salt NewVerifier accepts.
	MinVoterSaltBytes = 16

	defaultCacheTTL        = 15 * time.Minute
	defaultRefreshCooldown = 10 * time.Second
	defaultHTTPTimeout     = 5 * time.Second
	maxTokenBytes          = 16 << 10
	maxJWKSBytes           = 256 << 10
	maxRedirects           = 3
	maxKidBytes            = 256
	nbfLeeway              = 30 * time.Second
	// maxNumericDate bounds exp/nbf (about year 318857) so float to time conversion cannot overflow.
	maxNumericDate = 1e13
)

var (
	// ErrInvalidToken wraps every rejection of a malformed, unsigned, mis-signed or out-of-policy token.
	ErrInvalidToken = errors.New("idauth: invalid token")
	// ErrPasskeyRequired is returned for an otherwise valid token whose amr claim lacks "webauthn".
	ErrPasskeyRequired = errors.New("idauth: passkey (webauthn) authentication required")
	// ErrUnknownKey is returned (wrapped in ErrInvalidToken) when no usable JWKS key matches the kid.
	ErrUnknownKey = errors.New("idauth: no usable signing key for kid")
	// ErrJWKSUnavailable is returned (wrapped in ErrInvalidToken) when the JWKS cannot be fetched.
	ErrJWKSUnavailable = errors.New("idauth: jwks unavailable")
)

// invalid builds an ErrInvalidToken error with a fixed, value-free reason.
func invalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidToken, reason)
}

// Config configures a Verifier.
type Config struct {
	Issuer          string        // defaults to DefaultIssuer
	JWKSURL         string        // defaults to DefaultJWKSURL; https, or http on a loopback host
	Audiences       []string      // required: accepted OAuth client IDs
	VoterSalt       []byte        // required: at least MinVoterSaltBytes bytes
	CacheTTL        time.Duration // defaults to 15m
	RefreshCooldown time.Duration // defaults to 10s; minimum gap between JWKS fetches
	Now             func() time.Time
	// HTTPClient supplies the transport for JWKS fetches. It is cloned: the clone always refuses
	// cross-scheme redirects, follows at most 3, and times out after at most 5s.
	HTTPClient *http.Client
}

// VerifiedIdentity is a verified passkey login. Subject is the issuer's stable user ID: keep it in
// memory only and derive stored voter keys with Verifier.VoterHash.
type VerifiedIdentity struct {
	Issuer    string
	Subject   string `json:"-"`
	Audience  string // the configured audience the token matched
	ExpiresAt time.Time
	AMR       []string
	// Nonce is the token's optional OIDC nonce claim; empty when the token carries none.
	Nonce string `json:"-"`
}

// Verifier verifies Automagik ID tokens against a cached JWKS. It is safe for concurrent use.
type Verifier struct {
	issuer    string
	jwksURL   string
	audiences map[string]bool
	salt      []byte
	ttl       time.Duration
	cooldown  time.Duration
	now       func() time.Time
	client    *http.Client

	mu          sync.Mutex
	keys        map[string]ed25519.PublicKey
	fetchedAt   time.Time // last successful fetch
	lastAttempt time.Time // last fetch attempt, successful or not
	fetched     bool
}

// NewVerifier validates cfg and returns a Verifier. It fails closed on a missing audience, a short
// or missing voter salt, or a JWKS URL that is neither https nor loopback http.
func NewVerifier(cfg Config) (*Verifier, error) {
	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		issuer = DefaultIssuer
	}
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if jwksURL == "" {
		jwksURL = DefaultJWKSURL
	}
	if err := validateJWKSURL(jwksURL); err != nil {
		return nil, err
	}
	auds := map[string]bool{}
	for _, a := range cfg.Audiences {
		if a = strings.TrimSpace(a); a != "" {
			auds[a] = true
		}
	}
	if len(auds) == 0 {
		return nil, errors.New("idauth: at least one audience is required")
	}
	if len(cfg.VoterSalt) < MinVoterSaltBytes {
		return nil, fmt.Errorf("idauth: voter salt must be at least %d bytes", MinVoterSaltBytes)
	}
	v := &Verifier{
		issuer:    issuer,
		jwksURL:   jwksURL,
		audiences: auds,
		salt:      bytes.Clone(cfg.VoterSalt),
		ttl:       cfg.CacheTTL,
		cooldown:  cfg.RefreshCooldown,
		now:       cfg.Now,
		client:    cfg.HTTPClient,
	}
	if v.ttl <= 0 {
		v.ttl = defaultCacheTTL
	}
	if v.cooldown <= 0 {
		v.cooldown = defaultRefreshCooldown
	}
	if v.now == nil {
		v.now = time.Now
	}
	v.client = safeHTTPClient(cfg.HTTPClient)
	return v, nil
}

// safeHTTPClient returns a client for JWKS fetches. A custom client is cloned, keeping its
// transport, so injecting one can never disable the redirect policy or the 5s timeout.
func safeHTTPClient(custom *http.Client) *http.Client {
	c := &http.Client{}
	if custom != nil {
		c.Transport = custom.Transport
		c.Timeout = custom.Timeout
	}
	if c.Timeout <= 0 || c.Timeout > defaultHTTPTimeout {
		c.Timeout = defaultHTTPTimeout
	}
	c.CheckRedirect = checkRedirect
	return c
}

// Issuer returns the configured issuer.
func (v *Verifier) Issuer() string { return v.issuer }

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("idauth: too many jwks redirects")
	}
	if len(via) > 0 && req.URL.Scheme != via[0].URL.Scheme {
		return errors.New("idauth: cross-scheme jwks redirect refused")
	}
	return nil
}

func validateJWKSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return errors.New("idauth: jwks url must be an absolute https url")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
	}
	return errors.New("idauth: jwks url must use https (http only for localhost)")
}

// VoterHash returns the lowercase hex HMAC-SHA256(VoterSalt, arenaID + ":" + Issuer + ":" + Subject):
// a stable per-arena voter key that reveals neither the subject nor any profile data.
func (v *Verifier) VoterHash(arenaID string, id VerifiedIdentity) string {
	m := hmac.New(sha256.New, v.salt)
	m.Write([]byte(arenaID + ":" + id.Issuer + ":" + id.Subject))
	return hex.EncodeToString(m.Sum(nil))
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

// audience accepts a JSON string or an array whose every element is a JSON string, and nothing
// else: a null or non-string element anywhere rejects the whole claim.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) > 0 && b[0] == '"':
		s, ok := jsonString(b)
		if !ok {
			return errors.New("aud must be a string or an array of strings")
		}
		*a = audience{s}
		return nil
	case len(b) > 0 && b[0] == '[':
		list, ok := jsonStringArray(b)
		if !ok {
			return errors.New("aud must be a string or an array of strings")
		}
		*a = audience(list)
		return nil
	}
	return errors.New("aud must be a string or an array of strings")
}

// jsonString decodes raw only when it is a JSON string literal (never null, a number or an object).
func jsonString(raw []byte) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// jsonStringArray decodes raw only when it is a JSON array whose every element is a string.
func jsonStringArray(raw []byte) ([]string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil {
		return nil, false
	}
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		s, ok := jsonString(e)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

type jwtClaims struct {
	Iss *string         `json:"iss"`
	Sub *string         `json:"sub"`
	Aud audience        `json:"aud"`
	Exp json.RawMessage `json:"exp"`
	Nbf json.RawMessage `json:"nbf"`
	AMR json.RawMessage `json:"amr"`
	// Azp is optional; when the key is present it must be a JSON string (never null).
	Azp json.RawMessage `json:"azp"`
	// Nonce is optional; when present it must be a JSON string.
	Nonce json.RawMessage `json:"nonce"`
}

// VerifyPasskey verifies rawToken's signature and claims and requires a WebAuthn login.
func (v *Verifier) VerifyPasskey(ctx context.Context, rawToken string) (VerifiedIdentity, error) {
	return v.verify(ctx, rawToken, "")
}

// verify implements VerifyPasskey. A non-empty clientID additionally requires the token to be
// issued to that client: clientID must be one of its audiences, and azp, when present, must equal it.
func (v *Verifier) verify(ctx context.Context, rawToken, clientID string) (VerifiedIdentity, error) {
	if len(rawToken) == 0 || len(rawToken) > maxTokenBytes {
		return VerifiedIdentity{}, invalid("token size out of bounds")
	}
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return VerifiedIdentity{}, invalid("token must have three segments")
	}
	headerJSON, err := decodeSegment(parts[0])
	if err != nil {
		return VerifiedIdentity{}, invalid("malformed header encoding")
	}
	payloadJSON, err := decodeSegment(parts[1])
	if err != nil {
		return VerifiedIdentity{}, invalid("malformed payload encoding")
	}
	sig, err := decodeSegment(parts[2])
	if err != nil {
		return VerifiedIdentity{}, invalid("malformed signature encoding")
	}

	var rawHeader map[string]json.RawMessage
	if err := json.Unmarshal(headerJSON, &rawHeader); err != nil || rawHeader == nil {
		return VerifiedIdentity{}, invalid("malformed header")
	}
	if _, ok := rawHeader["crit"]; ok {
		return VerifiedIdentity{}, invalid("unsupported critical header parameters")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerJSON, &hdr); err != nil {
		return VerifiedIdentity{}, invalid("malformed header")
	}
	if hdr.Alg != "EdDSA" {
		return VerifiedIdentity{}, invalid("unsupported alg")
	}
	if hdr.Kid == "" || len(hdr.Kid) > maxKidBytes {
		return VerifiedIdentity{}, invalid("missing or oversized kid")
	}
	if len(sig) != ed25519.SignatureSize {
		return VerifiedIdentity{}, invalid("bad signature length")
	}

	pub, err := v.key(ctx, hdr.Kid)
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return VerifiedIdentity{}, invalid("signature verification failed")
	}

	var c jwtClaims
	dec := json.NewDecoder(bytes.NewReader(payloadJSON))
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		return VerifiedIdentity{}, invalid("malformed claims")
	}
	if dec.More() {
		return VerifiedIdentity{}, invalid("trailing data after claims")
	}
	if c.Iss == nil || *c.Iss != v.issuer {
		return VerifiedIdentity{}, invalid("issuer mismatch")
	}
	matched := ""
	for _, a := range c.Aud {
		if clientID != "" {
			if a == clientID && v.audiences[a] {
				matched = a
				break
			}
			continue
		}
		if v.audiences[a] {
			matched = a
			break
		}
	}
	if matched == "" {
		return VerifiedIdentity{}, invalid("audience mismatch")
	}
	if len(c.Azp) != 0 {
		azp, ok := jsonString(c.Azp)
		if !ok {
			return VerifiedIdentity{}, invalid("malformed azp")
		}
		if clientID != "" && azp != clientID {
			return VerifiedIdentity{}, invalid("authorized party mismatch")
		}
	}
	nonce := ""
	if raw := bytes.TrimSpace(c.Nonce); len(raw) != 0 {
		if raw[0] != '"' || json.Unmarshal(raw, &nonce) != nil {
			return VerifiedIdentity{}, invalid("malformed nonce")
		}
	}
	now := v.now()
	if len(c.Exp) == 0 {
		return VerifiedIdentity{}, invalid("missing exp")
	}
	exp, ok := numericDate(c.Exp)
	if !ok {
		return VerifiedIdentity{}, invalid("malformed exp")
	}
	if !exp.After(now) {
		return VerifiedIdentity{}, invalid("token expired")
	}
	if len(c.Nbf) != 0 {
		nbf, ok := numericDate(c.Nbf)
		if !ok {
			return VerifiedIdentity{}, invalid("malformed nbf")
		}
		if now.Add(nbfLeeway).Before(nbf) {
			return VerifiedIdentity{}, invalid("token not yet valid")
		}
	}
	if c.Sub == nil || strings.TrimSpace(*c.Sub) == "" {
		return VerifiedIdentity{}, invalid("missing sub")
	}
	amr, err := passkeyAMR(c.AMR)
	if err != nil {
		return VerifiedIdentity{}, err
	}
	return VerifiedIdentity{
		Issuer:    v.issuer,
		Subject:   *c.Sub,
		Audience:  matched,
		ExpiresAt: exp,
		AMR:       amr,
		Nonce:     nonce,
	}, nil
}

// decodeSegment strictly decodes one unpadded base64url segment. The stdlib decoder skips CR and
// LF even in strict mode, so the alphabet is checked first.
func decodeSegment(seg string) ([]byte, error) {
	if seg == "" {
		return nil, errors.New("empty segment")
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return nil, errors.New("non-base64url byte")
		}
	}
	return base64.RawURLEncoding.Strict().DecodeString(seg)
}

// numericDate parses a JSON number (never a string or null) as seconds since the epoch.
func numericDate(raw json.RawMessage) (time.Time, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !(raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return time.Time{}, false
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > maxNumericDate {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)), true
}

// passkeyAMR requires amr to list "webauthn". A missing or non-array amr is ErrPasskeyRequired;
// an array holding any non-string element (null included) is a malformed token.
func passkeyAMR(raw json.RawMessage) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, ErrPasskeyRequired
	}
	amr, ok := jsonStringArray(raw)
	if !ok {
		return nil, invalid("malformed amr")
	}
	for _, m := range amr {
		if m == "webauthn" {
			return amr, nil
		}
	}
	return nil, ErrPasskeyRequired
}

// key returns the Ed25519 key for kid, refreshing the JWKS when the cache is stale or lacks kid.
// Fetches are serialized and at most one starts per RefreshCooldown, so a flood of unknown kids
// cannot amplify into a flood of JWKS requests.
func (v *Verifier) key(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	fresh := v.fetched && now.Sub(v.fetchedAt) < v.ttl
	if fresh {
		if k, ok := v.keys[kid]; ok {
			return k, nil
		}
	}
	if !v.lastAttempt.IsZero() && now.Sub(v.lastAttempt) < v.cooldown {
		if fresh {
			return nil, ErrUnknownKey
		}
		return nil, ErrJWKSUnavailable
	}
	v.lastAttempt = now
	keys, err := v.fetch(ctx)
	if err != nil {
		return nil, ErrJWKSUnavailable
	}
	v.keys = keys
	v.fetchedAt = now
	v.fetched = true
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	return nil, ErrUnknownKey
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	X   string `json:"x"`
	D   string `json:"d"`
}

func (v *Verifier) fetch(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	// A caller disconnecting must not abort a shared refresh and arm the cooldown; the client
	// timeout still bounds the request.
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, application/jwk-set+json")
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJWKSBytes))
		return nil, errors.New("unexpected jwks status")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxJWKSBytes {
		return nil, errors.New("jwks too large")
	}
	return parseJWKS(body)
}

// parseJWKS keeps only well-formed public Ed25519 signing keys. Entries of other types are
// skipped; a kid listed more than once is dropped as ambiguous unless every listing is the same
// Ed25519 key.
func parseJWKS(body []byte) (map[string]ed25519.PublicKey, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, errors.New("malformed jwks")
	}
	type entry struct {
		pub ed25519.PublicKey
		ok  bool
	}
	byKid := map[string][]entry{}
	var order []string
	for _, raw := range set.Keys {
		var k jwk
		if json.Unmarshal(raw, &k) != nil || k.Kid == "" {
			continue
		}
		pub, ok := k.ed25519()
		if _, seen := byKid[k.Kid]; !seen {
			order = append(order, k.Kid)
		}
		byKid[k.Kid] = append(byKid[k.Kid], entry{pub, ok})
	}
	keys := map[string]ed25519.PublicKey{}
	for _, kid := range order {
		entries := byKid[kid]
		first := entries[0]
		usable := first.ok
		for _, e := range entries[1:] {
			if !e.ok || !usable || !e.pub.Equal(first.pub) {
				usable = false
				break
			}
		}
		if usable {
			keys[kid] = first.pub
		}
	}
	return keys, nil
}

func (k jwk) ed25519() (ed25519.PublicKey, bool) {
	if k.Kty != "OKP" || k.Crv != "Ed25519" || k.D != "" {
		return nil, false
	}
	if k.Alg != "" && k.Alg != "EdDSA" {
		return nil, false
	}
	if k.Use != "" && k.Use != "sig" {
		return nil, false
	}
	x, err := decodeSegment(k.X)
	if err != nil || len(x) != ed25519.PublicKeySize {
		return nil, false
	}
	return ed25519.PublicKey(x), true
}
