package idauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	oauthClientID     = "realism-bench"
	oauthClientSecret = "s3cret-client-secret-never-leak"
)

// grant is what the mock IdP remembers about an authorization code.
type grant struct {
	challenge string
	nonce     any // claim value; nil omits the claim
	sub       string
	amr       []string
	aud       any
}

// mockIdP serves a JWKS and a token endpoint that checks client_secret_basic and S256 PKCE.
type mockIdP struct {
	*httptest.Server
	key testKey
	clk *clock

	mu       sync.Mutex
	grants   map[string]grant
	lastForm url.Values
	tokens   int
}

func newMockIdP(t *testing.T, clk *clock) *mockIdP {
	t.Helper()
	m := &mockIdP{key: newTestKey(t, "idp-key"), clk: clk, grants: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{m.key.jwk()}})
	})
	mux.HandleFunc("/api/auth/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.tokens++
		id, secret, ok := r.BasicAuth()
		if r.Method != http.MethodPost || !ok || id != oauthClientID || secret != oauthClientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.lastForm = r.PostForm
		g, found := m.grants[r.PostForm.Get("code")]
		delete(m.grants, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("grant_type") != "authorization_code" || !found ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge ||
			r.PostForm.Get("redirect_uri") == "" || r.PostForm.Get("client_secret") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		claims := baseClaims(m.clk.now())
		claims["sub"] = g.sub
		claims["amr"] = g.amr
		claims["aud"] = oauthClientID
		if g.aud != nil {
			claims["aud"] = g.aud
		}
		if g.nonce != nil {
			claims["nonce"] = g.nonce
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "opaque", "token_type": "Bearer",
			"id_token": signToken(t, m.key, hdr(m.key.kid), claims),
		})
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

type oauthFixture struct {
	idp    *mockIdP
	clk    *clock
	v      *Verifier
	client *OAuthClient
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	clk := &clock{t: time.Now()}
	idp := newMockIdP(t, clk)
	v, err := NewVerifier(Config{
		Issuer: testIssuer, JWKSURL: idp.URL + "/api/auth/jwks",
		Audiences: []string{oauthClientID, testAudience}, VoterSalt: testSalt, Now: clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewOAuthClient(OAuthConfig{
		Verifier: v, ClientID: oauthClientID, ClientSecret: oauthClientSecret,
		AuthorizeURL: idp.URL + "/api/auth/oauth2/authorize",
		TokenURL:     idp.URL + "/api/auth/oauth2/token",
		RedirectURI:  DefaultRedirectURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &oauthFixture{idp: idp, clk: clk, v: v, client: c}
}

// login starts a flow and has the IdP issue a code for g (its challenge filled in from the
// authorize URL). It returns the callback request the browser would send.
func (f *oauthFixture) login(t *testing.T, returnTo string, g grant, nonceFromFlow bool) (*http.Request, url.Values) {
	t.Helper()
	authURL, flow, err := f.client.StartLogin(returnTo)
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	g.challenge = q.Get("code_challenge")
	if nonceFromFlow {
		g.nonce = q.Get("nonce")
	}
	code := "code-" + q.Get("state")[:8]
	f.idp.mu.Lock()
	f.idp.grants[code] = g
	f.idp.mu.Unlock()
	cb := httptest.NewRequest("GET", DefaultRedirectURI+"?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(q.Get("state")), nil)
	cb.AddCookie(flow)
	return cb, q
}

func passkeyGrant(sub string) grant { return grant{sub: sub, amr: []string{"webauthn"}} }

func assertNoSecret(t *testing.T, where string, s string) {
	t.Helper()
	for _, secret := range []string{oauthClientSecret, string(testSalt), testSubject} {
		if strings.Contains(s, secret) {
			t.Fatalf("%s leaks %q: %s", where, secret, s)
		}
	}
}

func TestOAuthEndToEndMatchesBearerVoterHash(t *testing.T) {
	f := newOAuthFixture(t)
	cb, q := f.login(t, "https://automagik.si/alexandria/benchmarks/?tab=arena#vote", passkeyGrant(testSubject), true)

	for k, want := range map[string]string{
		"response_type": "code", "client_id": oauthClientID, "redirect_uri": DefaultRedirectURI,
		"scope": "openid", "code_challenge_method": "S256",
	} {
		if q.Get(k) != want {
			t.Fatalf("authorize %s = %q, want %q", k, q.Get(k), want)
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if b, err := base64.RawURLEncoding.DecodeString(q.Get(k)); err != nil || len(b) != 32 {
			t.Fatalf("authorize %s must be 32 random bytes base64url: %q", k, q.Get(k))
		}
	}
	if q.Has("client_secret") {
		t.Fatal("authorize URL must never carry the client secret")
	}

	ret, sess, clear, status, err := f.client.CompleteCallback(context.Background(), cb)
	if err != nil || status != 200 {
		t.Fatalf("callback: %d %v", status, err)
	}
	if ret != "https://automagik.si/alexandria/benchmarks/?tab=arena#vote" {
		t.Fatalf("returnTo = %q", ret)
	}
	if clear.Name != DefaultFlowCookieName || clear.MaxAge != -1 || clear.Path != FlowCookiePath || !clear.HttpOnly || !clear.Secure || clear.SameSite != http.SameSiteLaxMode {
		t.Fatalf("bad clear flow cookie %+v", clear)
	}
	if sess.Name != DefaultSessionCookieName || sess.Path != "/api/v1/" || !sess.HttpOnly || !sess.Secure ||
		sess.SameSite != http.SameSiteLaxMode || sess.MaxAge != int(DefaultSessionTTL.Seconds()) {
		t.Fatalf("bad session cookie %+v", sess)
	}
	assertNoSecret(t, "session cookie", sess.String())
	if strings.Contains(sess.Value, "webauthn") || strings.Contains(sess.Value, testIssuer) {
		t.Fatal("session cookie must hold no plaintext claims")
	}
	f.idp.mu.Lock()
	form := f.idp.lastForm
	f.idp.mu.Unlock()
	if form.Get("redirect_uri") != DefaultRedirectURI || form.Get("grant_type") != "authorization_code" {
		t.Fatalf("unexpected token form %v", form)
	}

	req := httptest.NewRequest("GET", "https://realism.automagik.si/api/v1/auth/me", nil)
	req.AddCookie(sess)
	id, present, err := f.client.VerifySessionCookie(req)
	if err != nil || !present || id.Subject != testSubject || id.Issuer != testIssuer {
		t.Fatalf("VerifySessionCookie: %+v %v %v", id, present, err)
	}
	bearer, err := f.v.VerifyPasskey(context.Background(), signToken(t, f.idp.key, hdr(f.idp.key.kid), baseClaims(f.clk.now())))
	if err != nil {
		t.Fatal(err)
	}
	for _, arena := range []string{"visual-realism", "another-arena"} {
		if f.v.VoterHash(arena, id) != f.v.VoterHash(arena, bearer) {
			t.Fatalf("%s: cookie and bearer voter hashes differ", arena)
		}
	}

	// A fresh client with the same salt (a restarted pod) still accepts the cookie.
	c2, err := NewOAuthClient(OAuthConfig{Verifier: f.v, ClientID: oauthClientID, ClientSecret: oauthClientSecret})
	if err != nil {
		t.Fatal(err)
	}
	if _, present, err := c2.VerifySessionCookie(req); err != nil || !present {
		t.Fatalf("restart must keep sessions: %v", err)
	}
	if _, present, err := f.client.VerifySessionCookie(httptest.NewRequest("GET", "/", nil)); present || err != nil {
		t.Fatal("absent cookie must be (false, nil)")
	}
}

func TestValidateReturnTo(t *testing.T) {
	f := newOAuthFixture(t)
	good := map[string]string{
		"":                              "https://realism.automagik.si/",
		"https://realism.automagik.si/": "https://realism.automagik.si/",
		"https://realism.automagik.si/a/b?x=1#frag":   "https://realism.automagik.si/a/b?x=1#frag",
		"https://automagik.si/alexandria/":            "https://automagik.si/alexandria/",
		"https://automagik.si/alexandria/benchmarks/": "https://automagik.si/alexandria/benchmarks/",
		"/arena":                         "https://realism.automagik.si/arena",
		"HTTPS://Realism.Automagik.si/x": "https://realism.automagik.si/x",
	}
	for in, want := range good {
		got, err := f.client.ValidateReturnTo(in)
		if err != nil || got != want {
			t.Fatalf("ValidateReturnTo(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"https://evil.com", "https://evil.com/", "https://automagik.si.evil.com/alexandria/",
		"https://automagik.si/alexandria/../../etc", "https://automagik.si/alexandria/%2e%2e/etc",
		"https://automagik.si/alexandria/./x", "https://automagik.si/alexandria//x",
		"//evil.com", "//evil.com/alexandria/", "javascript:alert(1)", "data:text/html,hi",
		"https://realism.automagik.si/\r\nSet-Cookie: x=y", "https://realism.automagik.si/\n",
		"https://realism.automagik.si\\@evil.com/", "/\\evil.com", "https://user@realism.automagik.si/",
		"https://automagik.si/", "https://automagik.si/alexandriax", "https://automagik.si/alexandria",
		"http://realism.automagik.si/", "https://realism.automagik.si:8443/", "ftp://realism.automagik.si/",
		"realism.automagik.si/", "https:realism.automagik.si/", "https://realism.automagik.si/\t",
		"/" + strings.Repeat("a", 3000),
	}
	for _, in := range bad {
		if got, err := f.client.ValidateReturnTo(in); err == nil {
			t.Fatalf("ValidateReturnTo(%q) accepted as %q", in, got)
		}
		if _, _, err := f.client.StartLogin(in); err == nil {
			t.Fatalf("StartLogin(%q) must refuse", in)
		}
	}

	// A loopback redirect URI also allows its own origin.
	local, err := NewOAuthClient(OAuthConfig{
		Verifier: f.v, ClientID: oauthClientID, ClientSecret: oauthClientSecret,
		RedirectURI: "http://127.0.0.1:4173/api/v1/auth/callback",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := local.ValidateReturnTo("http://127.0.0.1:4173/arena"); err != nil || got != "http://127.0.0.1:4173/arena" {
		t.Fatalf("loopback return: %q %v", got, err)
	}
	if _, err := local.ValidateReturnTo("http://127.0.0.1:9999/arena"); err == nil {
		t.Fatal("other loopback port must be refused")
	}
	_, flow, err := local.StartLogin("")
	if err != nil || flow.Secure {
		t.Fatalf("loopback flow cookie must not be Secure: %+v %v", flow, err)
	}
}

func TestOAuthCallbackRejections(t *testing.T) {
	ctx := context.Background()
	expect := func(t *testing.T, f *oauthFixture, name string, r *http.Request, wantStatus int, wantCode string) {
		t.Helper()
		ret, sess, clear, status, err := f.client.CompleteCallback(ctx, r)
		var ce *CallbackError
		if err == nil || status != wantStatus || sess != nil || ret != "" || !errors.As(err, &ce) || ce.Code != wantCode {
			t.Fatalf("%s: want %d %s, got %d %v sess=%v", name, wantStatus, wantCode, status, err, sess)
		}
		if clear == nil || clear.MaxAge != -1 {
			t.Fatalf("%s: flow cookie must always be cleared", name)
		}
		assertNoSecret(t, name, err.Error())
	}

	t.Run("idp error is not reflected", func(t *testing.T) {
		f := newOAuthFixture(t)
		r := httptest.NewRequest("GET", DefaultRedirectURI+"?error=access_denied&error_description=%3Cscript%3Ealert(1)%3C/script%3E", nil)
		expect(t, f, "access_denied", r, 401, "access_denied")
		r = httptest.NewRequest("GET", DefaultRedirectURI+"?error=%3Cscript%3E", nil)
		expect(t, f, "unknown error", r, 401, "idp_error")
	})

	t.Run("state", func(t *testing.T) {
		f := newOAuthFixture(t)
		cb, _ := f.login(t, "", passkeyGrant(testSubject), true)
		wrong := cb.Clone(ctx)
		q := wrong.URL.Query()
		q.Set("state", "AAAA"+q.Get("state")[4:])
		wrong.URL.RawQuery = q.Encode()
		expect(t, f, "wrong state", wrong, 401, "invalid_state")
		noState := cb.Clone(ctx)
		q = noState.URL.Query()
		q.Del("state")
		noState.URL.RawQuery = q.Encode()
		expect(t, f, "missing state", noState, 401, "invalid_state")
		noCookie := httptest.NewRequest("GET", cb.URL.String(), nil)
		expect(t, f, "missing flow cookie", noCookie, 401, "missing_login_flow")
		tampered := httptest.NewRequest("GET", cb.URL.String(), nil)
		ck, _ := cb.Cookie(DefaultFlowCookieName)
		tampered.AddCookie(&http.Cookie{Name: DefaultFlowCookieName, Value: flipLast(ck.Value)})
		expect(t, f, "tampered flow cookie", tampered, 401, "invalid_login_flow")

		if _, _, _, status, err := f.client.CompleteCallback(ctx, cb); err != nil || status != 200 {
			t.Fatalf("legit callback after failures: %d %v", status, err)
		}
		expect(t, f, "replayed callback", cb, 401, "replayed_state")
	})

	t.Run("expired flow", func(t *testing.T) {
		f := newOAuthFixture(t)
		cb, _ := f.login(t, "", passkeyGrant(testSubject), true)
		f.clk.add(DefaultFlowTTL + time.Second)
		expect(t, f, "expired flow", cb, 401, "login_flow_expired")
	})

	t.Run("nonce", func(t *testing.T) {
		f := newOAuthFixture(t)
		cb, _ := f.login(t, "", passkeyGrant(testSubject), false) // no nonce claim
		expect(t, f, "missing nonce", cb, 401, "invalid_nonce")
		g := passkeyGrant(testSubject)
		g.nonce = "some-other-nonce"
		cb, _ = f.login(t, "", g, false)
		expect(t, f, "mismatched nonce", cb, 401, "invalid_nonce")
		g.nonce = 12345
		cb, _ = f.login(t, "", g, false)
		expect(t, f, "non-string nonce", cb, 401, "invalid_id_token")
	})

	t.Run("passkey required", func(t *testing.T) {
		f := newOAuthFixture(t)
		cb, _ := f.login(t, "", grant{sub: testSubject, amr: []string{"whatsapp"}}, true)
		expect(t, f, "whatsapp", cb, 403, "passkey_required")
		_, _, _, _, err := f.client.CompleteCallback(ctx, cb)
		if !errors.Is(err, ErrPasskeyRequired) && !strings.Contains(err.Error(), "replayed") {
			t.Fatalf("unexpected %v", err)
		}
	})

	t.Run("token audience must be this client", func(t *testing.T) {
		f := newOAuthFixture(t)
		g := passkeyGrant(testSubject)
		g.aud = testAudience // accepted by the verifier, but issued to another client
		cb, _ := f.login(t, "", g, true)
		expect(t, f, "foreign audience", cb, 401, "invalid_id_token")
	})

	t.Run("bad code and bad secret", func(t *testing.T) {
		f := newOAuthFixture(t)
		cb, _ := f.login(t, "", passkeyGrant(testSubject), true)
		q := cb.URL.Query()
		q.Set("code", "never-issued")
		cb.URL.RawQuery = q.Encode()
		expect(t, f, "unknown code", cb, 401, "invalid_grant")

		wrongSecret, err := NewOAuthClient(OAuthConfig{
			Verifier: f.v, ClientID: oauthClientID, ClientSecret: "wrong-secret",
			AuthorizeURL: f.idp.URL + "/authorize", TokenURL: f.idp.URL + "/api/auth/oauth2/token",
		})
		if err != nil {
			t.Fatal(err)
		}
		f2 := *f
		f2.client = wrongSecret
		cb, _ = f2.login(t, "", passkeyGrant(testSubject), true)
		expect(t, &f2, "wrong secret", cb, 401, "invalid_grant")

		cb, _ = f.login(t, "", passkeyGrant(testSubject), true)
		q = cb.URL.Query()
		q.Del("code")
		cb.URL.RawQuery = q.Encode()
		expect(t, f, "missing code", cb, 400, "missing_code")
	})
}

func flipLast(s string) string {
	b := []byte(s)
	if b[len(b)-1] == 'A' {
		b[len(b)-1] = 'B'
	} else {
		b[len(b)-1] = 'A'
	}
	return string(b)
}

func TestVerifySessionCookieRejections(t *testing.T) {
	f := newOAuthFixture(t)
	cb, _ := f.login(t, "", passkeyGrant(testSubject), true)
	_, sess, _, _, err := f.client.CompleteCallback(context.Background(), cb)
	if err != nil {
		t.Fatal(err)
	}
	check := func(name, value string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
		r.AddCookie(&http.Cookie{Name: DefaultSessionCookieName, Value: value})
		id, present, err := f.client.VerifySessionCookie(r)
		if !present || err == nil || !errors.Is(err, ErrInvalidSession) || id.Subject != "" {
			t.Fatalf("%s: want invalid session, got %+v %v %v", name, id, present, err)
		}
		assertNoSecret(t, name, err.Error())
	}
	check("tampered", flipLast(sess.Value))
	check("garbage", "not-a-cookie")
	check("empty", "")
	check("truncated", sess.Value[:20])

	// A flow cookie sealed with the flow key never opens as a session.
	_, flow, err := f.client.StartLogin("")
	if err != nil {
		t.Fatal(err)
	}
	check("flow cookie as session", flow.Value)

	// Another salt (another deployment) cannot forge or read sessions.
	other, err := NewVerifier(Config{Issuer: testIssuer, JWKSURL: f.idp.URL + "/api/auth/jwks", Audiences: []string{oauthClientID}, VoterSalt: []byte("a-completely-different-salt")})
	if err != nil {
		t.Fatal(err)
	}
	oc, err := NewOAuthClient(OAuthConfig{Verifier: other, ClientID: oauthClientID, ClientSecret: oauthClientSecret})
	if err != nil {
		t.Fatal(err)
	}
	forged, err := seal(oc.sessionAEAD, sessionAAD, sessionPayload{V: 1, Iss: testIssuer, Sub: "x", Tier: sessionTier, Exp: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	check("foreign salt", forged)

	// Correctly sealed but out of policy.
	for name, p := range map[string]sessionPayload{
		"wrong version": {V: 2, Iss: testIssuer, Sub: "x", Tier: sessionTier, Exp: f.clk.now().Add(time.Hour).Unix()},
		"wrong tier":    {V: 1, Iss: testIssuer, Sub: "x", Tier: "unverified", Exp: f.clk.now().Add(time.Hour).Unix()},
		"wrong issuer":  {V: 1, Iss: "https://evil.example/api/auth", Sub: "x", Tier: sessionTier, Exp: f.clk.now().Add(time.Hour).Unix()},
		"empty sub":     {V: 1, Iss: testIssuer, Sub: " ", Tier: sessionTier, Exp: f.clk.now().Add(time.Hour).Unix()},
	} {
		v, err := seal(f.client.sessionAEAD, sessionAAD, p)
		if err != nil {
			t.Fatal(err)
		}
		check(name, v)
	}

	f.clk.add(DefaultSessionTTL + time.Second)
	check("expired", sess.Value)
}

func TestNewOAuthClientFailsClosed(t *testing.T) {
	v, err := NewVerifier(Config{Audiences: []string{oauthClientID}, VoterSalt: testSalt})
	if err != nil {
		t.Fatal(err)
	}
	base := OAuthConfig{Verifier: v, ClientID: oauthClientID, ClientSecret: oauthClientSecret}
	bad := map[string]func(*OAuthConfig){
		"no verifier":           func(c *OAuthConfig) { c.Verifier = nil },
		"no client id":          func(c *OAuthConfig) { c.ClientID = " " },
		"no secret":             func(c *OAuthConfig) { c.ClientSecret = "" },
		"id not an audience":    func(c *OAuthConfig) { c.ClientID = "other-client" },
		"http token url":        func(c *OAuthConfig) { c.TokenURL = "http://id.automagik.si/api/auth/oauth2/token" },
		"http authorize url":    func(c *OAuthConfig) { c.AuthorizeURL = "http://id.automagik.si/authorize" },
		"http redirect uri":     func(c *OAuthConfig) { c.RedirectURI = "http://realism.automagik.si/api/v1/auth/callback" },
		"userinfo token url":    func(c *OAuthConfig) { c.TokenURL = "https://a:b@id.automagik.si/token" },
		"relative redirect uri": func(c *OAuthConfig) { c.RedirectURI = "/api/v1/auth/callback" },
		"other redirect path":   func(c *OAuthConfig) { c.RedirectURI = "https://realism.automagik.si/cb" },
		"bad return prefix":     func(c *OAuthConfig) { c.AllowedReturnPrefixes = []string{"javascript:x"} },
		"same cookie names":     func(c *OAuthConfig) { c.CookieName, c.FlowCookieName = "x", "x" },
		"bad cookie name":       func(c *OAuthConfig) { c.CookieName = "a;b" },
	}
	for name, mut := range bad {
		c := base
		mut(&c)
		oc, err := NewOAuthClient(c)
		if err == nil || oc != nil {
			t.Fatalf("%s: expected error", name)
		}
		if strings.Contains(err.Error(), oauthClientSecret) {
			t.Fatalf("%s: error leaks the client secret", name)
		}
	}
	for _, ok := range []string{"http://localhost:4173/api/v1/auth/callback", "http://127.0.0.1/api/v1/auth/callback", "http://[::1]:8080/api/v1/auth/callback", DefaultRedirectURI} {
		c := base
		c.RedirectURI = ok
		if _, err := NewOAuthClient(c); err != nil {
			t.Fatalf("redirect %s: %v", ok, err)
		}
	}
}

func TestStartLoginFlowCookie(t *testing.T) {
	f := newOAuthFixture(t)
	authURL, flow, err := f.client.StartLogin("")
	if err != nil {
		t.Fatal(err)
	}
	if flow.Name != DefaultFlowCookieName || flow.Path != "/api/v1/auth/callback" || !flow.HttpOnly || !flow.Secure ||
		flow.SameSite != http.SameSiteLaxMode || flow.MaxAge != int(DefaultFlowTTL.Seconds()) {
		t.Fatalf("bad flow cookie %+v", flow)
	}
	u, _ := url.Parse(authURL)
	q := u.Query()
	for _, k := range []string{"state", "nonce"} {
		if strings.Contains(flow.Value, q.Get(k)) {
			t.Fatalf("flow cookie must not hold %s in plaintext", k)
		}
	}
	assertNoSecret(t, "authorize url", authURL)
	_, flow2, _ := f.client.StartLogin("")
	if flow.Value == flow2.Value {
		t.Fatal("each login must get a fresh flow")
	}
}
