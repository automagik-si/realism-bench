package idauth

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testIssuer   = "https://id.example.test/api/auth"
	testAudience = "realism-client"
	testSubject  = "user-7f3a-secret-subject"
)

var testSalt = []byte("0123456789abcdef-test-salt")

type testKey struct {
	kid  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newTestKey(t *testing.T, kid string) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{kid: kid, pub: pub, priv: priv}
}

func (k testKey) jwk() map[string]any {
	return map[string]any{
		"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": k.kid,
		"x": base64.RawURLEncoding.EncodeToString(k.pub),
	}
}

// jwksServer serves a mutable key set and counts fetches.
type jwksServer struct {
	*httptest.Server
	mu    sync.Mutex
	keys  []map[string]any
	hits  atomic.Int64
	raw   []byte // when set, served verbatim
	extra []map[string]any
}

func newJWKSServer(t *testing.T, keys ...testKey) *jwksServer {
	t.Helper()
	js := &jwksServer{}
	js.set(keys...)
	js.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		js.hits.Add(1)
		js.mu.Lock()
		defer js.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if js.raw != nil {
			_, _ = w.Write(js.raw)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": append(append([]map[string]any{}, js.keys...), js.extra...)})
	}))
	t.Cleanup(js.Close)
	return js
}

func (js *jwksServer) set(keys ...testKey) {
	js.mu.Lock()
	defer js.mu.Unlock()
	js.keys = nil
	for _, k := range keys {
		js.keys = append(js.keys, k.jwk())
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestVerifier(t *testing.T, js *jwksServer, clk *clock) *Verifier {
	t.Helper()
	v, err := NewVerifier(Config{
		Issuer:    testIssuer,
		JWKSURL:   js.URL + "/api/auth/jwks",
		Audiences: []string{" " + testAudience + " ", testAudience, "other-client"},
		VoterSalt: testSalt,
		Now:       clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func signToken(t *testing.T, k testKey, header, claims map[string]any) string {
	t.Helper()
	h := b64(mustJSON(t, header))
	p := b64(mustJSON(t, claims))
	sig := ed25519.Sign(k.priv, []byte(h+"."+p))
	return h + "." + p + "." + b64(sig)
}

func baseClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss": testIssuer,
		"sub": testSubject,
		"aud": testAudience,
		"exp": now.Add(10 * time.Minute).Unix(),
		"iat": now.Unix(),
		"amr": []string{"webauthn"},
	}
}

func hdr(kid string) map[string]any { return map[string]any{"alg": "EdDSA", "kid": kid, "typ": "JWT"} }

func assertNoLeak(t *testing.T, err error, tok string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error()
	for _, secret := range []string{testSubject, string(testSalt), tok} {
		if secret != "" && strings.Contains(msg, secret) {
			t.Fatalf("error leaks sensitive value: %q", msg)
		}
	}
}

func TestVerifyPasskeyValidStringAndArrayAud(t *testing.T) {
	k := newTestKey(t, "k1")
	js := newJWKSServer(t, k)
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	v := newTestVerifier(t, js, clk)

	c := baseClaims(clk.now())
	id, err := v.VerifyPasskey(context.Background(), signToken(t, k, hdr("k1"), c))
	if err != nil {
		t.Fatalf("string aud: %v", err)
	}
	if id.Issuer != testIssuer || id.Subject != testSubject || id.Audience != testAudience || !id.ExpiresAt.Equal(clk.now().Add(10*time.Minute)) {
		t.Fatalf("unexpected identity %+v", id)
	}

	c["aud"] = []string{"someone-else", "other-client"}
	c["amr"] = []string{"pwd", "webauthn"}
	id, err = v.VerifyPasskey(context.Background(), signToken(t, k, hdr("k1"), c))
	if err != nil || id.Audience != "other-client" {
		t.Fatalf("array aud: id=%+v err=%v", id, err)
	}
	if js.hits.Load() != 1 {
		t.Fatalf("expected one cached jwks fetch, got %d", js.hits.Load())
	}
}

func TestVerifyPasskeyRotationAndCooldown(t *testing.T) {
	k1 := newTestKey(t, "k1")
	k2 := newTestKey(t, "k2")
	js := newJWKSServer(t, k1)
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	v := newTestVerifier(t, js, clk)
	ctx := context.Background()

	if _, err := v.VerifyPasskey(ctx, signToken(t, k1, hdr("k1"), baseClaims(clk.now()))); err != nil {
		t.Fatal(err)
	}
	// Rotate: the issuer now publishes k2. After the cooldown, an unknown kid refreshes the cache.
	js.set(k1, k2)
	clk.add(11 * time.Second)
	if _, err := v.VerifyPasskey(ctx, signToken(t, k2, hdr("k2"), baseClaims(clk.now()))); err != nil {
		t.Fatalf("rotated kid should verify after refresh: %v", err)
	}
	if js.hits.Load() != 2 {
		t.Fatalf("expected a refresh on unknown kid, hits=%d", js.hits.Load())
	}

	// A flood of unknown kids inside the cooldown triggers no further fetches.
	stranger := newTestKey(t, "nope")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.VerifyPasskey(ctx, signToken(t, stranger, hdr("nope"), baseClaims(clk.now())))
			if !errors.Is(err, ErrUnknownKey) || !errors.Is(err, ErrInvalidToken) {
				t.Errorf("expected unknown key, got %v", err)
			}
		}()
	}
	wg.Wait()
	if js.hits.Load() != 2 {
		t.Fatalf("cooldown must suppress refresh flood, hits=%d", js.hits.Load())
	}
	// Known keys keep verifying from cache during the cooldown.
	if _, err := v.VerifyPasskey(ctx, signToken(t, k1, hdr("k1"), baseClaims(clk.now()))); err != nil {
		t.Fatal(err)
	}
	// After the cooldown one more unknown kid costs exactly one fetch.
	clk.add(11 * time.Second)
	_, _ = v.VerifyPasskey(ctx, signToken(t, stranger, hdr("nope"), baseClaims(clk.now())))
	_, _ = v.VerifyPasskey(ctx, signToken(t, stranger, hdr("nope"), baseClaims(clk.now())))
	if js.hits.Load() != 3 {
		t.Fatalf("expected exactly one refresh after cooldown, hits=%d", js.hits.Load())
	}
	// Cache TTL expiry refreshes even a known kid; a removed key stops verifying.
	js.set(k2)
	clk.add(16 * time.Minute)
	if _, err := v.VerifyPasskey(ctx, signToken(t, k1, hdr("k1"), baseClaims(clk.now()))); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("removed key must fail after ttl refresh, got %v", err)
	}
}

func TestVerifyPasskeyJWKSHygiene(t *testing.T) {
	good := newTestKey(t, "good")
	dupA := newTestKey(t, "dup")
	dupB := newTestKey(t, "dup")
	same := newTestKey(t, "same")
	js := newJWKSServer(t, good, dupA, dupB, same, same)
	js.extra = []map[string]any{
		{"kty": "RSA", "kid": "rsa", "n": "abc", "e": "AQAB"},
		{"kty": "OKP", "crv": "X25519", "kid": "x", "x": b64(make([]byte, 32))},
		{"kty": "OKP", "crv": "Ed25519", "kid": "short", "x": b64(make([]byte, 31))},
		{"kty": "OKP", "crv": "Ed25519", "kid": "enc", "use": "enc", "x": b64(good.pub)},
		{"kty": "OKP", "crv": "Ed25519", "kid": "priv", "x": b64(good.pub), "d": b64(make([]byte, 32))},
		{"kty": "RSA", "kid": "same-mixed", "n": "abc", "e": "AQAB"},
		{"kty": "OKP", "crv": "Ed25519", "kid": "same-mixed", "x": b64(good.pub)},
		{"kid": 7},
	}
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	v := newTestVerifier(t, js, clk)
	ctx := context.Background()
	if _, err := v.VerifyPasskey(ctx, signToken(t, good, hdr("good"), baseClaims(clk.now()))); err != nil {
		t.Fatalf("good key must survive malformed neighbours: %v", err)
	}
	if _, err := v.VerifyPasskey(ctx, signToken(t, same, hdr("same"), baseClaims(clk.now()))); err != nil {
		t.Fatalf("identical duplicate listing should be accepted: %v", err)
	}
	for _, tc := range []struct {
		kid string
		k   testKey
	}{{"dup", dupA}, {"dup", dupB}, {"enc", good}, {"priv", good}, {"same-mixed", good}} {
		if _, err := v.VerifyPasskey(ctx, signToken(t, tc.k, hdr(tc.kid), baseClaims(clk.now()))); !errors.Is(err, ErrUnknownKey) {
			t.Fatalf("kid %q must be unusable, got %v", tc.kid, err)
		}
	}
}

func TestVerifyPasskeyRejections(t *testing.T) {
	k := newTestKey(t, "k1")
	other := newTestKey(t, "k1")
	js := newJWKSServer(t, k)
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	v := newTestVerifier(t, js, clk)
	now := clk.now()
	ctx := context.Background()

	with := func(mut func(c map[string]any)) string {
		c := baseClaims(now)
		mut(c)
		return signToken(t, k, hdr("k1"), c)
	}
	valid := with(func(map[string]any) {})
	hp := strings.SplitN(valid, ".", 3)
	tampered := hp[0] + "." + b64([]byte(`{"iss":"`+testIssuer+`","sub":"attacker","aud":"`+testAudience+`","exp":9999999999,"amr":["webauthn"]}`)) + "." + hp[2]
	sigBytes, _ := base64.RawURLEncoding.DecodeString(hp[2])
	sigBytes[0] ^= 0xff
	flippedSig := hp[0] + "." + hp[1] + "." + b64(sigBytes)
	unsigned := func(h map[string]any) string {
		return b64(mustJSON(t, h)) + "." + hp[1] + "." + hp[2]
	}

	cases := []struct {
		name    string
		tok     string
		passkey bool // expect ErrPasskeyRequired instead of ErrInvalidToken
	}{
		{"empty", "", false},
		{"oversized", strings.Repeat("a", 16<<10+1), false},
		{"two segments", hp[0] + "." + hp[1], false},
		{"four segments", valid + ".x", false},
		{"padding", hp[0] + "=." + hp[1] + "." + hp[2], false},
		{"newline in segment", hp[0] + "\n." + hp[1] + "." + hp[2], false},
		{"std base64 chars", hp[0] + "." + hp[1] + ".+" + hp[2][1:], false},
		{"alg none", unsigned(map[string]any{"alg": "none", "kid": "k1"}), false},
		{"alg HS256", unsigned(map[string]any{"alg": "HS256", "kid": "k1"}), false},
		{"alg RS256", unsigned(map[string]any{"alg": "RS256", "kid": "k1"}), false},
		{"alg lowercase", unsigned(map[string]any{"alg": "eddsa", "kid": "k1"}), false},
		{"missing kid", signToken(t, k, map[string]any{"alg": "EdDSA"}, baseClaims(now)), false},
		{"crit header", signToken(t, k, map[string]any{"alg": "EdDSA", "kid": "k1", "crit": []string{"exp"}, "exp": 1}, baseClaims(now)), false},
		{"tampered payload", tampered, false},
		{"flipped signature", flippedSig, false},
		{"short signature", hp[0] + "." + hp[1] + "." + b64(sigBytes[:63]), false},
		{"wrong key same kid", signToken(t, other, hdr("k1"), baseClaims(now)), false},
		{"wrong iss", with(func(c map[string]any) { c["iss"] = "https://evil.example/api/auth" }), false},
		{"iss trailing slash", with(func(c map[string]any) { c["iss"] = testIssuer + "/" }), false},
		{"missing iss", with(func(c map[string]any) { delete(c, "iss") }), false},
		{"wrong aud", with(func(c map[string]any) { c["aud"] = "evil-client" }), false},
		{"wrong aud array", with(func(c map[string]any) { c["aud"] = []string{"evil", "worse"} }), false},
		{"aud number", with(func(c map[string]any) { c["aud"] = 7 }), false},
		{"aud object", with(func(c map[string]any) { c["aud"] = map[string]string{"a": testAudience} }), false},
		{"aud mixed array", with(func(c map[string]any) { c["aud"] = []any{testAudience, 3} }), false},
		{"missing aud", with(func(c map[string]any) { delete(c, "aud") }), false},
		{"expired", with(func(c map[string]any) { c["exp"] = now.Add(-time.Second).Unix() }), false},
		{"exp equals now", with(func(c map[string]any) { c["exp"] = now.Unix() }), false},
		{"exp missing", with(func(c map[string]any) { delete(c, "exp") }), false},
		{"exp string", with(func(c map[string]any) { c["exp"] = "9999999999" }), false},
		{"exp null", with(func(c map[string]any) { c["exp"] = nil }), false},
		{"exp huge", with(func(c map[string]any) { c["exp"] = 1e300 }), false},
		{"nbf future", with(func(c map[string]any) { c["nbf"] = now.Add(31 * time.Second).Unix() }), false},
		{"nbf null", with(func(c map[string]any) { c["nbf"] = nil }), false},
		{"nbf string", with(func(c map[string]any) { c["nbf"] = "soon" }), false},
		{"empty sub", with(func(c map[string]any) { c["sub"] = "  " }), false},
		{"missing sub", with(func(c map[string]any) { delete(c, "sub") }), false},
		{"sub number", with(func(c map[string]any) { c["sub"] = 42 }), false},
		{"amr pwd", with(func(c map[string]any) { c["amr"] = []string{"pwd"} }), true},
		{"amr whatsapp", with(func(c map[string]any) { c["amr"] = []string{"whatsapp"} }), true},
		{"amr string", with(func(c map[string]any) { c["amr"] = "webauthn" }), true},
		{"amr empty", with(func(c map[string]any) { c["amr"] = []string{} }), true},
		{"amr missing", with(func(c map[string]any) { delete(c, "amr") }), true},
		{"amr null", with(func(c map[string]any) { c["amr"] = nil }), true},
		{"amr case", with(func(c map[string]any) { c["amr"] = []string{"WebAuthn"} }), true},
		{"amr mixed types", with(func(c map[string]any) { c["amr"] = []any{"webauthn", 1} }), false},
		{"amr null element", with(func(c map[string]any) { c["amr"] = []any{"webauthn", nil} }), false},
		{"amr object element", with(func(c map[string]any) { c["amr"] = []any{"webauthn", map[string]any{}} }), false},
		{"aud null element", with(func(c map[string]any) { c["aud"] = []any{testAudience, nil} }), false},
		{"aud null first", with(func(c map[string]any) { c["aud"] = []any{nil, testAudience} }), false},
		{"aud nested array", with(func(c map[string]any) { c["aud"] = []any{testAudience, []string{"x"}} }), false},
		{"aud null", with(func(c map[string]any) { c["aud"] = nil }), false},
		{"azp null", with(func(c map[string]any) { c["azp"] = nil }), false},
		{"azp number", with(func(c map[string]any) { c["azp"] = 7 }), false},
		{"azp array", with(func(c map[string]any) { c["azp"] = []string{testAudience} }), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := v.VerifyPasskey(ctx, tc.tok)
			if err == nil {
				t.Fatalf("expected rejection, got %+v", id)
			}
			if tc.passkey {
				if !errors.Is(err, ErrPasskeyRequired) {
					t.Fatalf("expected ErrPasskeyRequired, got %v", err)
				}
			} else if !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("expected ErrInvalidToken, got %v", err)
			}
			if id.Subject != "" || id.Issuer != "" {
				t.Fatalf("rejected token must not return a subject")
			}
			assertNoLeak(t, err, tc.tok)
		})
	}

	// An absent azp is fine, and a string azp is accepted on the Bearer path.
	if _, err := v.VerifyPasskey(ctx, with(func(c map[string]any) { c["azp"] = "some-client" })); err != nil {
		t.Fatalf("string azp should pass: %v", err)
	}
	if _, err := v.VerifyPasskey(ctx, with(func(c map[string]any) { c["aud"] = []string{"x", testAudience} })); err != nil {
		t.Fatalf("all-string aud array should pass: %v", err)
	}

	// nbf inside the 30s leeway is accepted.
	if _, err := v.VerifyPasskey(ctx, with(func(c map[string]any) { c["nbf"] = now.Add(29 * time.Second).Unix() })); err != nil {
		t.Fatalf("nbf within leeway should pass: %v", err)
	}
}

func TestVoterHash(t *testing.T) {
	js := newJWKSServer(t)
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	v := newTestVerifier(t, js, clk)
	id := VerifiedIdentity{Issuer: testIssuer, Subject: testSubject}

	m := hmac.New(sha256.New, testSalt)
	m.Write([]byte("visual-realism:" + testIssuer + ":" + testSubject))
	want := hex.EncodeToString(m.Sum(nil))
	got := v.VoterHash("visual-realism", id)
	if got != want || got != strings.ToLower(got) || len(got) != 64 {
		t.Fatalf("VoterHash = %q, want %q", got, want)
	}
	if v.VoterHash("visual-realism", id) != got {
		t.Fatal("VoterHash must be deterministic")
	}
	if v.VoterHash("other-arena", id) == got {
		t.Fatal("arenas must be separated")
	}
	if v.VoterHash("visual-realism", VerifiedIdentity{Issuer: testIssuer, Subject: "someone-else"}) == got {
		t.Fatal("subjects must be separated")
	}
	if strings.Contains(got, testSubject) || strings.Contains(got, hex.EncodeToString([]byte(testSubject))) {
		t.Fatal("hash must not embed the subject")
	}

	// The salt is copied: mutating the caller's slice does not change the hash.
	salt := append([]byte(nil), testSalt...)
	v2, err := NewVerifier(Config{Issuer: testIssuer, JWKSURL: js.URL, Audiences: []string{testAudience}, VoterSalt: salt})
	if err != nil {
		t.Fatal(err)
	}
	before := v2.VoterHash("visual-realism", id)
	salt[0] ^= 0xff
	if v2.VoterHash("visual-realism", id) != before || before != want {
		t.Fatal("voter salt must be defensively copied")
	}
}

func TestNewVerifierFailsClosed(t *testing.T) {
	ok := Config{Audiences: []string{testAudience}, VoterSalt: testSalt}
	v, err := NewVerifier(ok)
	if err != nil {
		t.Fatalf("defaults should be valid: %v", err)
	}
	if v.Issuer() != DefaultIssuer || v.jwksURL != DefaultJWKSURL {
		t.Fatalf("defaults not applied: %q %q", v.Issuer(), v.jwksURL)
	}
	for name, mut := range map[string]func(c *Config){
		"nil salt":         func(c *Config) { c.VoterSalt = nil },
		"short salt":       func(c *Config) { c.VoterSalt = []byte("fifteen-bytes!!") },
		"no audiences":     func(c *Config) { c.Audiences = nil },
		"blank audiences":  func(c *Config) { c.Audiences = []string{" ", ""} },
		"http jwks":        func(c *Config) { c.JWKSURL = "http://id.automagik.si/api/auth/jwks" },
		"ftp jwks":         func(c *Config) { c.JWKSURL = "ftp://id.automagik.si/jwks" },
		"relative jwks":    func(c *Config) { c.JWKSURL = "/api/auth/jwks" },
		"userinfo jwks":    func(c *Config) { c.JWKSURL = "https://user:pw@id.automagik.si/jwks" },
		"http lookalike":   func(c *Config) { c.JWKSURL = "http://localhost.evil.com/jwks" },
		"http 127 lookalk": func(c *Config) { c.JWKSURL = "http://127.0.0.1.evil.com/jwks" },
	} {
		c := ok
		mut(&c)
		if _, err := NewVerifier(c); err == nil {
			t.Fatalf("%s: expected NewVerifier to fail", name)
		} else if strings.Contains(err.Error(), string(testSalt)) {
			t.Fatalf("%s: error leaks salt", name)
		}
	}
	for _, u := range []string{"http://localhost:8080/jwks", "http://127.0.0.1:9/jwks", "http://[::1]:9/jwks", "https://id.automagik.si/api/auth/jwks"} {
		c := ok
		c.JWKSURL = u
		if _, err := NewVerifier(c); err != nil {
			t.Fatalf("%s should be accepted: %v", u, err)
		}
	}
}

func TestJWKSFetchBoundsAndFailures(t *testing.T) {
	k := newTestKey(t, "k1")
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	ctx := context.Background()

	big := newJWKSServer(t, k)
	big.raw = []byte(`{"keys":[` + strings.Repeat(" ", 256<<10) + `]}`)
	if _, err := newTestVerifier(t, big, clk).VerifyPasskey(ctx, signToken(t, k, hdr("k1"), baseClaims(clk.now()))); !errors.Is(err, ErrJWKSUnavailable) {
		t.Fatalf("oversized jwks must be refused, got %v", err)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer down.Close()
	v, err := NewVerifier(Config{Issuer: testIssuer, JWKSURL: down.URL, Audiences: []string{testAudience}, VoterSalt: testSalt, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.VerifyPasskey(ctx, signToken(t, k, hdr("k1"), baseClaims(clk.now()))); !errors.Is(err, ErrJWKSUnavailable) {
		t.Fatalf("non-200 jwks must fail closed, got %v", err)
	}

	var redirects atomic.Int64
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer loop.Close()
	v, err = NewVerifier(Config{Issuer: testIssuer, JWKSURL: loop.URL, Audiences: []string{testAudience}, VoterSalt: testSalt, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.VerifyPasskey(ctx, signToken(t, k, hdr("k1"), baseClaims(clk.now()))); !errors.Is(err, ErrJWKSUnavailable) {
		t.Fatalf("redirect loop must fail closed, got %v", err)
	}
	if n := redirects.Load(); n > 3 {
		t.Fatalf("redirects must be bounded, followed %d", n)
	}

	// A custom client without a timeout or redirect policy is cloned with both safeguards.
	redirects.Store(0)
	custom := &http.Client{Transport: http.DefaultTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	v, err = NewVerifier(Config{Issuer: testIssuer, JWKSURL: loop.URL, Audiences: []string{testAudience}, VoterSalt: testSalt, Now: clk.now, HTTPClient: custom})
	if err != nil {
		t.Fatal(err)
	}
	if v.client == custom || v.client.Timeout != 5*time.Second || v.client.Transport != http.DefaultTransport || v.client.CheckRedirect == nil {
		t.Fatalf("custom client must be cloned with a 5s timeout and the safe redirect policy: %+v", v.client)
	}
	if _, err := v.VerifyPasskey(ctx, signToken(t, k, hdr("k1"), baseClaims(clk.now()))); !errors.Is(err, ErrJWKSUnavailable) {
		t.Fatalf("redirect loop through a custom client must fail closed, got %v", err)
	}
	if n := redirects.Load(); n > 3 {
		t.Fatalf("custom client redirects must be bounded, followed %d", n)
	}
	if custom.Timeout != 0 {
		t.Fatal("the caller's client must not be mutated")
	}
	slow := &http.Client{Timeout: time.Hour}
	v, err = NewVerifier(Config{Audiences: []string{testAudience}, VoterSalt: testSalt, HTTPClient: slow})
	if err != nil || v.client.Timeout != 5*time.Second {
		t.Fatalf("a longer custom timeout must be capped at 5s: %v %v", v.client.Timeout, err)
	}
	fast := &http.Client{Timeout: time.Second}
	if v, err = NewVerifier(Config{Audiences: []string{testAudience}, VoterSalt: testSalt, HTTPClient: fast}); err != nil || v.client.Timeout != time.Second {
		t.Fatalf("a shorter custom timeout is kept: %v %v", v.client.Timeout, err)
	}

	if err := checkRedirect(httptest.NewRequest("GET", "https://x/jwks", nil), []*http.Request{httptest.NewRequest("GET", "http://x/jwks", nil)}); err == nil {
		t.Fatal("cross-scheme redirect must be refused")
	}
}
