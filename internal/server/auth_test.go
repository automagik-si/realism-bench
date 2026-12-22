package server_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const (
	authIssuer   = "https://id.example.test/api/auth"
	authAudience = "realism-web"
	authSubject  = "subject-4b1d-do-not-leak"
	otherSubject = "subject-9c2e-also-private"
)

var authSalt = []byte("server-test-voter-salt-0123456789")

// idp is a local Automagik ID stand-in: an Ed25519 key published through a JWKS endpoint.
type idp struct {
	priv ed25519.PrivateKey
	ts   *httptest.Server
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{priv: priv}
	p.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": "test-key",
			"x": base64.RawURLEncoding.EncodeToString(pub),
		}}})
	}))
	t.Cleanup(p.ts.Close)
	return p
}

func (p *idp) verifier(t *testing.T) *idauth.Verifier {
	t.Helper()
	v, err := idauth.NewVerifier(idauth.Config{
		Issuer:    authIssuer,
		JWKSURL:   p.ts.URL + "/api/auth/jwks",
		Audiences: []string{authAudience},
		VoterSalt: authSalt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (p *idp) token(t *testing.T, sub string, amr any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	claims := map[string]any{
		"iss": authIssuer, "sub": sub, "aud": []string{authAudience},
		"exp": time.Now().Add(10 * time.Minute).Unix(), "iat": time.Now().Unix(),
		"email": "person@example.test", "name": "Private Person",
	}
	if amr != nil {
		claims["amr"] = amr
	}
	signing := enc(map[string]any{"alg": "EdDSA", "kid": "test-key", "typ": "JWT"}) + "." + enc(claims)
	return signing + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(p.priv, []byte(signing)))
}

func (p *idp) passkey(t *testing.T, sub string) string { return p.token(t, sub, []string{"webauthn"}) }

type reqOpt func(*http.Request)

func bearer(tok string) reqOpt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func rawAuth(v string) reqOpt { return func(r *http.Request) { r.Header.Set("Authorization", v) } }

func origin(o string) reqOpt { return func(r *http.Request) { r.Header.Set("Origin", o) } }

func call(t *testing.T, method, url string, body any, opts ...reqOpt) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, o := range opts {
		o(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, out
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

type pairResp struct {
	Available bool   `json:"available"`
	AllDone   bool   `json:"all_done"`
	PairID    string `json:"pair_id"`
}

type challengeResp struct {
	Available   bool   `json:"available"`
	AllDone     bool   `json:"all_done"`
	ChallengeID string `json:"challenge_id"`
}

// votingServer seeds one arena matchup (two systems on dusk-regatta) and one reality clip (solo-clip).
func votingServer(t *testing.T, opts server.Options) (*runstore.Store, *httptest.Server) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedRun(t, st, "dusk-regatta", "demo", "agy", "model-alpha", 60, 88)
	seedRun(t, st, "dusk-regatta", "alice", "dsh", "model-beta", 58, 84)
	seedRun(t, st, "solo-clip", "demo", "agy", "model-alpha", 60, 88)
	opts.Store = st
	srv := server.New(opts)
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return st, ts
}

func assertNoPII(t *testing.T, where string, b []byte) {
	t.Helper()
	for _, s := range []string{authSubject, otherSubject, string(authSalt), "person@example.test", "Private Person"} {
		if bytes.Contains(b, []byte(s)) {
			t.Fatalf("%s leaks %q: %s", where, s, b)
		}
	}
}

func TestAuthMe(t *testing.T) {
	p := newIDP(t)
	_, unconfigured := votingServer(t, server.Options{})
	if code, _, _ := call(t, "GET", unconfigured.URL+"/api/v1/auth/me", nil, bearer(p.passkey(t, authSubject))); code != 401 {
		t.Fatalf("unconfigured server must answer 401, got %d", code)
	}
	if code, _, _ := call(t, "GET", unconfigured.URL+"/api/v1/auth/me", nil); code != 401 {
		t.Fatalf("unconfigured server without token must answer 401, got %d", code)
	}

	_, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t)})
	me := ts.URL + "/api/v1/auth/me"
	tok := p.passkey(t, authSubject)
	for name, opt := range map[string]reqOpt{
		"missing":       func(*http.Request) {},
		"basic":         rawAuth("Basic dXNlcjpwYXNz"),
		"empty bearer":  rawAuth("Bearer "),
		"no scheme":     rawAuth(tok),
		"garbage":       bearer("not.a.token"),
		"tampered":      bearer(tok[:len(tok)-4] + "AAAA"),
		"password only": bearer(p.token(t, authSubject, []string{"pwd"})),
		"whatsapp":      bearer(p.token(t, authSubject, []string{"whatsapp"})),
		"no amr":        bearer(p.token(t, authSubject, nil)),
	} {
		code, h, body := call(t, "GET", me, nil, opt)
		if code != 401 || !strings.HasPrefix(h.Get("WWW-Authenticate"), "Bearer") {
			t.Fatalf("%s: expected 401 with Bearer challenge, got %d %q", name, code, h.Get("WWW-Authenticate"))
		}
		assertNoPII(t, name, body)
	}
	code, h, body := call(t, "GET", me, nil, bearer(tok))
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("valid passkey: %d %s", code, body)
	}
	assertNoPII(t, "auth/me", body)
	got := decode[map[string]any](t, body)
	if len(got) != 5 || got["verified"] != true || got["tier"] != "public-passkey" || got["issuer"] != authIssuer || got["auth_method"] != "bearer" {
		t.Fatalf("unexpected auth/me payload: %s", body)
	}
	if _, err := time.Parse(time.RFC3339, got["expires_at"].(string)); err != nil {
		t.Fatalf("expires_at must be RFC3339: %v", err)
	}
	if code, _, _ := call(t, "POST", me, nil, bearer(tok)); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST auth/me must be 405, got %d", code)
	}
}

func TestCORSOriginAllowlist(t *testing.T) {
	_, ts := votingServer(t, server.Options{})
	allowed := []string{
		"https://automagik.si", "https://realism.automagik.si", "https://a.b-c.automagik.si",
		"http://localhost", "http://localhost:5173", "http://127.0.0.1:4173",
		"http://[::1]", "http://[::1]:4173",
	}
	evil := []string{
		"https://evilautomagik.si", "https://automagik.si.evil.com", "http://sub.automagik.si",
		"http://automagik.si", "https://automagik.si:8443", "https://user@automagik.si",
		"https://automagik.si/path", "https://-bad.automagik.si", "https://bad_.automagik.si",
		"https://REALISM.automagik.si", "https://.automagik.si", "http://localhost.evil.com",
		"http://127.0.0.1.evil.com", "https://localhost", "null", "http://localhost:0",
		"http://localhost:99999", "https://automagik.si.", "https://[::1]", "http://[::1]:", "http://[::1]:0",
		"http://[0:0::1]:4173", "http://[::2]:4173", "http://[::1]:04173", "http://[::1]/",
	}
	type probe struct {
		method, path string
		preflight    string // Access-Control-Request-Method for OPTIONS
		publicRead   bool
	}
	probes := []probe{
		{"GET", "/api/v1/health", "", true},
		{"OPTIONS", "/api/v1/leaderboard", "GET", true},
		{"POST", "/api/v1/arena/vote", "", false},
		{"OPTIONS", "/api/v1/arena/vote", "POST", false},
		{"GET", "/api/v1/auth/me", "", false},
		{"OPTIONS", "/api/v1/auth/me", "GET", false},
		{"POST", "/api/v1/reality/vote", "", false},
		{"OPTIONS", "/api/v1/reality/vote", "POST", false},
		{"POST", "/api/v1/auth/logout", "", false},
		{"OPTIONS", "/api/v1/auth/logout", "POST", false},
		{"GET", "/api/v1/auth/login", "", false},
	}
	for _, pr := range probes {
		for _, o := range allowed {
			opts := []reqOpt{origin(o)}
			if pr.preflight != "" {
				opts = append(opts, rawHeader("Access-Control-Request-Method", pr.preflight))
			}
			_, h, _ := call(t, pr.method, ts.URL+pr.path, nil, opts...)
			if h.Get("Access-Control-Allow-Origin") != o || h.Get("Access-Control-Allow-Credentials") != "true" ||
				!strings.Contains(h.Get("Vary"), "Origin") || h.Get("Access-Control-Allow-Headers") != "Content-Type, Authorization" ||
				h.Get("Access-Control-Allow-Methods") != "GET, POST, PATCH, OPTIONS" {
				t.Fatalf("%s %s from %s: allowed origin not echoed with credentials: %v", pr.method, pr.path, o, h)
			}
		}
		for _, o := range append(evil, "") {
			opts := []reqOpt{}
			if o != "" {
				opts = append(opts, origin(o))
			}
			if pr.preflight != "" {
				opts = append(opts, rawHeader("Access-Control-Request-Method", pr.preflight))
			}
			_, h, _ := call(t, pr.method, ts.URL+pr.path, nil, opts...)
			acao := h.Get("Access-Control-Allow-Origin")
			if h.Get("Access-Control-Allow-Credentials") != "" || !strings.Contains(h.Get("Vary"), "Origin") {
				t.Fatalf("%s %s from %q: untrusted origin got credentials or no Vary: %v", pr.method, pr.path, o, h)
			}
			if o != "" && acao == o {
				t.Fatalf("%s %s: reflected untrusted origin %q", pr.method, pr.path, o)
			}
			if pr.publicRead && acao != "*" {
				t.Fatalf("%s %s from %q: public read should allow anonymous *, got %q", pr.method, pr.path, o, acao)
			}
			if !pr.publicRead && acao != "" {
				t.Fatalf("%s %s from %q: auth/mutating route must omit ACAO, got %q", pr.method, pr.path, o, acao)
			}
		}
	}

	// An explicit list replaces the defaults.
	_, custom := votingServer(t, server.Options{AllowedOrigins: []string{"https://judge.example.test"}})
	_, h, _ := call(t, "GET", custom.URL+"/api/v1/health", nil, origin("https://judge.example.test"))
	if h.Get("Access-Control-Allow-Origin") != "https://judge.example.test" || h.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("explicit origin not allowed: %v", h)
	}
	_, h, _ = call(t, "GET", custom.URL+"/api/v1/auth/me", nil, origin("https://realism.automagik.si"))
	if h.Get("Access-Control-Allow-Origin") != "" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("explicit list must replace the default allowlist: %v", h)
	}
}

func rawHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }

func TestVerifiedPasskeyVotingPersistsSaltedHashOnly(t *testing.T) {
	p := newIDP(t)
	v := p.verifier(t)
	st, ts := votingServer(t, server.Options{IDVerifier: v})
	tok := p.passkey(t, authSubject)
	wantHash := v.VoterHash("visual-realism", idauth.VerifiedIdentity{Issuer: authIssuer, Subject: authSubject})

	// Arena: the client-supplied voter is ignored in favour of the salted hash.
	code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&voter=spoofed", nil, bearer(tok))
	pr := decode[pairResp](t, body)
	if code != 200 || !pr.Available {
		t.Fatalf("verified pair: %d %s", code, body)
	}
	code, _, body = call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pr.PairID, "outcome": "A", "voter": "spoofed"}, bearer(tok))
	if code != 200 || !strings.Contains(string(body), `"voter_tier":"public-passkey"`) {
		t.Fatalf("verified arena vote: %d %s", code, body)
	}
	assertNoPII(t, "arena vote response", body)

	// Reality.
	code, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&voter=spoofed", nil, bearer(tok))
	ch := decode[challengeResp](t, body)
	if code != 200 || !ch.Available {
		t.Fatalf("verified reality next: %d %s", code, body)
	}
	code, _, body = call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": ch.ChallengeID, "realism_tier": 3, "voter": "spoofed"}, bearer(tok))
	if code != 200 || !strings.Contains(string(body), `"voter_tier":"public-passkey"`) {
		t.Fatalf("verified reality vote: %d %s", code, body)
	}
	assertNoPII(t, "reality vote response", body)

	votes, _ := st.ListVotes("")
	rvs, _ := st.ListRealityVotes("")
	if len(votes) != 1 || votes[0].Voter != wantHash || votes[0].VoterTier != "public-passkey" || votes[0].ArenaID != "visual-realism" {
		t.Fatalf("arena vote not stored under the salted hash: %+v", votes)
	}
	if len(rvs) != 1 || rvs[0].Voter != wantHash || rvs[0].VoterTier != "public-passkey" || rvs[0].ArenaID != "visual-realism" {
		t.Fatalf("reality vote not stored under the salted hash: %+v", rvs)
	}
	for _, path := range []string{st.VotesPath(), st.RealityVotesPath()} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		assertNoPII(t, path, raw)
		if bytes.Contains(raw, []byte("spoofed")) {
			t.Fatalf("client voter value persisted for a verified vote: %s", raw)
		}
	}

	// The verified voter's history follows the hash: both pools are exhausted for them.
	_, _, body = call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, bearer(tok))
	if pr := decode[pairResp](t, body); pr.Available || !pr.AllDone {
		t.Fatalf("verified voter should be done with the arena: %s", body)
	}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil, bearer(tok))
	if ch := decode[challengeResp](t, body); ch.Available || !ch.AllDone {
		t.Fatalf("verified voter should be done with reality: %s", body)
	}
	// An anonymous client cannot see or claim a verified voter's history by passing the hash.
	_, _, body = call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&voter="+wantHash, nil)
	if pr := decode[pairResp](t, body); !pr.Available {
		t.Fatalf("anonymous request must not inherit verified history: %s", body)
	}
	// Anonymous votes remain possible and are stored as unverified.
	code, _, body = call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "B", "voter": "anon-1"})
	if code != 200 || !strings.Contains(string(body), `"voter_tier":"unverified"`) {
		t.Fatalf("anonymous vote: %d %s", code, body)
	}
	votes, _ = st.ListVotes("")
	if len(votes) != 2 || votes[1].VoterTier != "unverified" || votes[1].Voter != "anon-1" {
		t.Fatalf("anonymous vote tier wrong: %+v", votes)
	}
}

func TestInvalidBearerNeverDowngradesToUnverified(t *testing.T) {
	p := newIDP(t)
	st, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t)})
	_, plain := votingServer(t, server.Options{})

	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	pairID := decode[pairResp](t, body).PairID
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil)
	challengeID := decode[challengeResp](t, body).ChallengeID

	bad := map[string]reqOpt{
		"password token": bearer(p.token(t, authSubject, []string{"pwd"})),
		"string amr":     bearer(p.token(t, authSubject, "webauthn")),
		"garbage":        bearer("a.b.c"),
		"basic scheme":   rawAuth("Basic Zm9vOmJhcg=="),
		"empty":          rawAuth(""),
	}
	for name, opt := range bad {
		for _, rq := range []struct {
			method, path string
			body         any
		}{
			{"GET", "/api/v1/arena/pair?task=dusk-regatta", nil},
			{"POST", "/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}},
			{"GET", "/api/v1/reality/next?task=solo-clip", nil},
			{"POST", "/api/v1/reality/vote", map[string]any{"challenge_id": challengeID, "guess": "ai"}},
		} {
			code, _, body := call(t, rq.method, ts.URL+rq.path, rq.body, opt)
			if code != 401 {
				t.Fatalf("%s on %s %s: expected 401, got %d %s", name, rq.method, rq.path, code, body)
			}
			assertNoPII(t, name, body)
		}
	}
	// A valid passkey token sent to a server without a verifier is refused, not counted anonymously.
	if code, _, _ := call(t, "GET", plain.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, bearer(p.passkey(t, authSubject))); code != 401 {
		t.Fatalf("unconfigured verifier must refuse Bearer tokens, got %d", code)
	}
	if votes, _ := st.ListVotes(""); len(votes) != 0 {
		t.Fatalf("rejected requests persisted arena votes: %+v", votes)
	}
	if rvs, _ := st.ListRealityVotes(""); len(rvs) != 0 {
		t.Fatalf("rejected requests persisted reality votes: %+v", rvs)
	}
	// The pair and challenge were not consumed by the refused attempts.
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}); code != 200 {
		t.Fatalf("pair should still accept a vote: %d %s", code, body)
	}
}

func TestOneVerifiedHumanOneVote(t *testing.T) {
	p := newIDP(t)
	st, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t)})
	tok := p.passkey(t, authSubject)

	newPair := func(tok string) string {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil, bearer(tok))
		pr := decode[pairResp](t, body)
		if code != 200 || !pr.Available {
			t.Fatalf("pair: %d %s", code, body)
		}
		return pr.PairID
	}
	newChallenge := func(tok string) string {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil, bearer(tok))
		ch := decode[challengeResp](t, body)
		if code != 200 || !ch.Available {
			t.Fatalf("challenge: %d %s", code, body)
		}
		return ch.ChallengeID
	}

	// Sequential: a second pair for the same matchup (sides possibly swapped) is refused.
	first := newPair(tok)
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": first, "outcome": "A"}, bearer(tok)); code != 200 {
		t.Fatalf("first vote: %d %s", code, body)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": first, "outcome": "B"}, bearer(tok)); code != 409 {
		t.Fatalf("pair replay must be 409, got %d", code)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": newPair(tok), "outcome": "B"}, bearer(tok)); code != 409 {
		t.Fatalf("second verified vote on the same matchup must be 409, got %d", code)
	}
	// Another human can still vote on that matchup.
	other := p.passkey(t, otherSubject)
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": newPair(other), "outcome": "B"}, bearer(other)); code != 200 {
		t.Fatalf("other human vote: %d %s", code, body)
	}

	c1 := newChallenge(tok)
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": c1, "guess": "ai"}, bearer(tok)); code != 200 {
		t.Fatalf("first reality vote: %d %s", code, body)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": c1, "guess": "real"}, bearer(tok)); code != 409 {
		t.Fatalf("challenge replay must be 409, got %d", code)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": newChallenge(tok), "guess": "real"}, bearer(tok)); code != 409 {
		t.Fatalf("second verified vote on the same clip must be 409, got %d", code)
	}

	// Concurrent: a fresh human races many pairs and challenges for one matchup/clip; exactly one lands.
	racer := p.passkey(t, "subject-racer")
	const n = 12
	var pairs, challenges []string
	for i := 0; i < n; i++ {
		pairs = append(pairs, newPair(racer))
		challenges = append(challenges, newChallenge(racer))
	}
	var mu sync.Mutex
	codes := map[string]map[int]int{"arena": {}, "reality": {}}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(id string) {
			defer wg.Done()
			<-start
			code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": id, "outcome": "tie"}, bearer(racer))
			mu.Lock()
			codes["arena"][code]++
			mu.Unlock()
		}(pairs[i])
		go func(id string) {
			defer wg.Done()
			<-start
			code, _, _ := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": id, "realism_tier": 2}, bearer(racer))
			mu.Lock()
			codes["reality"][code]++
			mu.Unlock()
		}(challenges[i])
	}
	close(start)
	wg.Wait()
	for kind, c := range codes {
		if c[200] != 1 || c[409] != n-1 {
			t.Fatalf("%s race: want exactly one 200 and %d 409s, got %v", kind, n-1, c)
		}
	}
	votes, _ := st.ListVotes("")
	rvs, _ := st.ListRealityVotes("")
	if len(votes) != 3 || len(rvs) != 2 {
		t.Fatalf("expected 3 arena and 2 reality votes on disk, got %d and %d", len(votes), len(rvs))
	}
}

func TestAnonymousPairReplayIsRefusedUnderRace(t *testing.T) {
	st, ts := votingServer(t, server.Options{})
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	pairID := decode[pairResp](t, body).PairID
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"})
			mu.Lock()
			codes[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[200] != 1 || codes[409] != 9 {
		t.Fatalf("pair must be recorded once, got %v", codes)
	}
	if votes, _ := st.ListVotes(""); len(votes) != 1 {
		t.Fatalf("expected one stored vote, got %d", len(votes))
	}
}

func TestRequireVerifiedVotes(t *testing.T) {
	p := newIDP(t)
	st, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t), RequireVerifiedVotes: true})

	code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	if code != 200 {
		t.Fatalf("anonymous browsing should still work: %d %s", code, body)
	}
	pairID := decode[pairResp](t, body).PairID
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A", "voter": "anon"}); code != 401 {
		t.Fatalf("anonymous arena vote must be 401, got %d", code)
	}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil)
	chID := decode[challengeResp](t, body).ChallengeID
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": chID, "guess": "ai"}); code != 401 {
		t.Fatalf("anonymous reality vote must be 401, got %d", code)
	}
	if votes, _ := st.ListVotes(""); len(votes) != 0 {
		t.Fatalf("anonymous vote persisted: %+v", votes)
	}
	tok := p.passkey(t, authSubject)
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, bearer(tok)); code != 200 {
		t.Fatalf("verified vote should pass: %d %s", code, body)
	}
}

type lbResp struct {
	VoteTier               string                  `json:"vote_tier"`
	TotalVotes             int                     `json:"total_votes"`
	TotalRealityVotes      int                     `json:"total_reality_votes"`
	VerifiedVotes          int                     `json:"verified_votes"`
	UnverifiedVotes        int                     `json:"unverified_votes"`
	VerifiedRealityVotes   int                     `json:"verified_reality_votes"`
	UnverifiedRealityVotes int                     `json:"unverified_reality_votes"`
	Rows                   []server.LeaderboardRow `json:"rows"`
}

func TestLeaderboardVoteTierSeparation(t *testing.T) {
	p := newIDP(t)
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := seedRun(t, st, "dusk-regatta", "demo", "agy", "model-alpha", 60, 88)
	b := seedRun(t, st, "dusk-regatta", "alice", "dsh", "model-beta", 58, 84)
	now := time.Now().UTC()
	add := func(id, voter, tier, seg, outcome string) {
		if err := st.AppendVote(runstore.VoteRecord{ID: id, Task: "dusk-regatta", Segment: seg, RunA: a.Meta.ID, RunB: b.Meta.ID,
			Outcome: outcome, Voter: voter, VoterTier: tier, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	// Verified humans lean alpha; person 1 votes the same run pair on two segments, which must not
	// break the Bradley-Terry fit (only their first ballot is fitted). Three unverified votes (one
	// legacy, tier-less) prefer beta.
	add("v1", "hash-person-1", "public-passkey", "", "A")
	add("v2", "hash-person-1", "public-passkey", "wide", "A")
	add("v3", "hash-person-2", "public-passkey", "", "B")
	add("v4", "hash-person-3", "public-passkey", "", "A")
	add("u1", "anon", "unverified", "", "B")
	add("u2", "anon", "", "", "B")
	add("u3", "local-voter", "unverified", "", "B")
	for i, tier := range []string{"public-passkey", "unverified", ""} {
		if err := st.AppendRealityVote(runstore.RealityVote{ID: "r" + string(rune('0'+i)), SuiteVersion: "1.0", Task: "dusk-regatta",
			ClipID: a.Meta.ID, Guess: "ai", RealismTier: 2, Voter: "x", VoterTier: tier, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}

	get := func(ts *httptest.Server, q string) (int, lbResp) {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard"+q, nil)
		if code != 200 {
			return code, lbResp{}
		}
		return code, decode[lbResp](t, body)
	}
	verified := httptest.NewServer(server.New(server.Options{Store: st, IDVerifier: p.verifier(t)}).Handler())
	defer verified.Close()
	legacy := httptest.NewServer(server.New(server.Options{Store: st}).Handler())
	defer legacy.Close()

	check := func(name string, got lbResp, tier string, votes, rvotes int) {
		t.Helper()
		if got.VoteTier != tier || got.TotalVotes != votes || got.TotalRealityVotes != rvotes ||
			got.VerifiedVotes != 4 || got.UnverifiedVotes != 3 || got.VerifiedRealityVotes != 1 || got.UnverifiedRealityVotes != 2 {
			t.Fatalf("%s: unexpected tier summary %+v", name, got)
		}
	}
	_, def := get(verified, "")
	check("verifier default", def, "public-passkey", 4, 1)
	_, pub := get(legacy, "?tier=public-passkey")
	check("explicit public", pub, "public-passkey", 4, 1)
	_, all := get(verified, "?tier=all")
	check("explicit all", all, "all", 7, 3)
	_, legacyDef := get(legacy, "")
	check("no verifier default", legacyDef, "all", 7, 3)
	_, viaVoteTier := get(verified, "?vote_tier=all")
	check("vote_tier param", viaVoteTier, "all", 7, 3)

	row := func(r lbResp, model string) server.LeaderboardRow {
		for _, x := range r.Rows {
			if x.Model == model {
				return x
			}
		}
		t.Fatalf("no row for %s in %+v", model, r.Rows)
		return server.LeaderboardRow{}
	}
	alphaPub, betaPub := row(pub, "model-alpha"), row(pub, "model-beta")
	// Votes/Wins come from the rating.Aggregate receipt, which refuses one voter key on one run pair
	// twice: these counts prove person 1's segment repeat was folded instead of failing the fit.
	if alphaPub.Votes != 3 || alphaPub.Wins != 2 || alphaPub.Losses != 1 || betaPub.Wins != 1 {
		t.Fatalf("public tier must count only verified votes: alpha=%+v beta=%+v", alphaPub, betaPub)
	}
	if alphaPub.Rating <= betaPub.Rating {
		t.Fatalf("verified majority should rank alpha first: alpha=%.1f beta=%.1f", alphaPub.Rating, betaPub.Rating)
	}
	if a, b := row(all, "model-alpha"), row(all, "model-beta"); a.Votes != 6 || a.Wins != 2 || b.Wins != 4 {
		t.Fatalf("all tier must count every vote: alpha=%+v beta=%+v", a, b)
	}

	for _, q := range []string{"?tier=verified", "?tier=unverified", "?vote_tier=anchored", "?tier=everything"} {
		if code, _ := get(verified, q); code != 400 {
			t.Fatalf("%s must be 400, got %d", q, code)
		}
	}
	if code, _ := get(verified, "?tier=anchored"); code != 200 {
		t.Fatalf("scene tier filter must keep working, got %d", code)
	}
}

// --- Automagik ID backend-for-frontend login ---

const (
	bffClientID     = "realism-bench"
	bffClientSecret = "bff-client-secret-never-leak"
	bffRedirectURI  = "http://127.0.0.1:4173/api/v1/auth/callback"
	trustedOrigin   = "https://automagik.si"
)

// bff is a mock Automagik ID that also runs the token endpoint: it checks client_secret_basic
// and the S256 PKCE verifier, and mints a passkey ID token carrying the login's nonce.
type bff struct {
	*idp
	ts     *httptest.Server
	offset atomic.Int64 // seconds added to the verifier's clock
	mu     sync.Mutex
	codes  map[string]bffGrant
}

type bffGrant struct {
	challenge, nonce, sub string
	amr                   []string
}

func newBFF(t *testing.T) *bff {
	t.Helper()
	b := &bff{idp: newIDP(t), codes: map[string]bffGrant{}}
	mux := http.NewServeMux()
	mux.Handle("/api/auth/jwks", b.idp.ts.Config.Handler)
	mux.HandleFunc("/api/auth/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != bffClientID || secret != bffClientSecret || r.ParseForm() != nil {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		b.mu.Lock()
		g, found := b.codes[r.PostForm.Get("code")]
		delete(b.codes, r.PostForm.Get("code"))
		b.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !found || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || r.PostForm.Get("redirect_uri") != bffRedirectURI {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": b.mint(t, g)})
	})
	b.ts = httptest.NewServer(mux)
	t.Cleanup(b.ts.Close)
	return b
}

func (b *bff) mint(t *testing.T, g bffGrant) string {
	enc := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	claims := map[string]any{
		"iss": authIssuer, "sub": g.sub, "aud": bffClientID, "azp": bffClientID, "nonce": g.nonce,
		"exp": time.Now().Add(10 * time.Minute).Unix(), "iat": time.Now().Unix(), "amr": g.amr,
		"email": "person@example.test", "name": "Private Person",
	}
	signing := enc(map[string]any{"alg": "EdDSA", "kid": "test-key", "typ": "JWT"}) + "." + enc(claims)
	return signing + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(b.priv, []byte(signing)))
}

func (b *bff) now() time.Time { return time.Now().Add(time.Duration(b.offset.Load()) * time.Second) }

// options returns server options whose Bearer verifier and BFF client share one salt.
func (b *bff) options(t *testing.T) server.Options {
	t.Helper()
	v, err := idauth.NewVerifier(idauth.Config{
		Issuer: authIssuer, JWKSURL: b.ts.URL + "/api/auth/jwks",
		Audiences: []string{authAudience, bffClientID}, VoterSalt: authSalt, Now: b.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	oc, err := idauth.NewOAuthClient(idauth.OAuthConfig{
		Verifier: v, ClientID: bffClientID, ClientSecret: bffClientSecret,
		AuthorizeURL: b.ts.URL + "/api/auth/oauth2/authorize",
		TokenURL:     b.ts.URL + "/api/auth/oauth2/token",
		RedirectURI:  bffRedirectURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server.Options{IDVerifier: v, OAuth: oc}
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func withCookie(c *http.Cookie) reqOpt { return func(r *http.Request) { r.AddCookie(c) } }

func rawGet(t *testing.T, url string, opts ...reqOpt) *http.Response {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		o(req)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// startLogin hits /auth/login and has the mock IdP authorize sub with amr; it returns the
// callback URL (on ts) and the flow cookie the browser holds.
func (b *bff) startLogin(t *testing.T, ts *httptest.Server, returnTo, sub string, amr []string) (string, *http.Cookie) {
	t.Helper()
	resp := rawGet(t, ts.URL+"/api/v1/auth/login?return_to="+url.QueryEscape(returnTo))
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("login: %d %v", resp.StatusCode, resp.Header)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), b.ts.URL+"/api/auth/oauth2/authorize?") {
		t.Fatalf("login must redirect to the IdP, got %q", resp.Header.Get("Location"))
	}
	q := loc.Query()
	if q.Get("client_id") != bffClientID || q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != bffRedirectURI || q.Has("client_secret") {
		t.Fatalf("bad authorize query %v", q)
	}
	flow := cookieNamed(resp, idauth.DefaultFlowCookieName)
	if flow == nil || !flow.HttpOnly || flow.Path != idauth.FlowCookiePath || flow.SameSite != http.SameSiteLaxMode {
		t.Fatalf("bad flow cookie %+v", flow)
	}
	code := "code-" + q.Get("state")[:10]
	b.mu.Lock()
	b.codes[code] = bffGrant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), sub: sub, amr: amr}
	b.mu.Unlock()
	return ts.URL + "/api/v1/auth/callback?code=" + code + "&state=" + url.QueryEscape(q.Get("state")), flow
}

// signIn runs the full login and returns the voter session cookie.
func (b *bff) signIn(t *testing.T, ts *httptest.Server, sub string) *http.Cookie {
	t.Helper()
	cb, flow := b.startLogin(t, ts, "", sub, []string{"webauthn"})
	resp := rawGet(t, cb, withCookie(flow))
	sess := cookieNamed(resp, idauth.DefaultSessionCookieName)
	if resp.StatusCode != http.StatusFound || sess == nil {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("callback: %d %s", resp.StatusCode, body)
	}
	return sess
}

func TestBFFLoginCookieVoteLogout(t *testing.T) {
	b := newBFF(t)
	st, ts := votingServer(t, b.options(t))

	if resp := rawGet(t, ts.URL+"/api/v1/auth/login?return_to="+url.QueryEscape("https://evil.com/")); resp.StatusCode != 400 {
		t.Fatalf("open redirect return_to must be 400, got %d", resp.StatusCode)
	}

	returnTo := "https://automagik.si/alexandria/benchmarks/"
	cb, flow := b.startLogin(t, ts, returnTo, authSubject, []string{"webauthn"})
	resp := rawGet(t, cb, withCookie(flow))
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != returnTo || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("callback: %d %v", resp.StatusCode, resp.Header)
	}
	sess := cookieNamed(resp, idauth.DefaultSessionCookieName)
	clear := cookieNamed(resp, idauth.DefaultFlowCookieName)
	if sess == nil || !sess.HttpOnly || sess.Path != "/api/v1/" || sess.SameSite != http.SameSiteLaxMode || sess.MaxAge != int(idauth.DefaultSessionTTL.Seconds()) {
		t.Fatalf("bad session cookie %+v", sess)
	}
	if clear == nil || clear.MaxAge != -1 {
		t.Fatalf("callback must clear the flow cookie: %+v", clear)
	}
	assertNoPII(t, "session cookie", []byte(sess.Value))
	if strings.Contains(sess.Value, bffClientSecret) {
		t.Fatal("session cookie leaks the client secret")
	}

	// Replaying the callback fails closed and reflects only a fixed code.
	replay := rawGet(t, cb, withCookie(flow))
	body, _ := io.ReadAll(replay.Body)
	if replay.StatusCode != 401 || decode[map[string]any](t, body)["error"] != "replayed_state" || cookieNamed(replay, idauth.DefaultSessionCookieName) != nil {
		t.Fatalf("replayed callback: %d %s", replay.StatusCode, body)
	}

	code, h, body := call(t, "GET", ts.URL+"/api/v1/auth/me", nil, withCookie(sess))
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("auth/me via cookie: %d %s", code, body)
	}
	assertNoPII(t, "auth/me", body)
	me := decode[map[string]any](t, body)
	if me["auth_method"] != "cookie" || me["tier"] != "public-passkey" || me["verified"] != true || bytes.Contains(body, []byte(sess.Value)) {
		t.Fatalf("unexpected auth/me: %s", body)
	}

	code, _, body = call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, withCookie(sess))
	pr := decode[pairResp](t, body)
	if code != 200 || !pr.Available {
		t.Fatalf("pair: %d %s", code, body)
	}
	code, _, body = call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pr.PairID, "outcome": "A", "voter": "spoofed"},
		withCookie(sess), origin(trustedOrigin))
	if code != 200 {
		t.Fatalf("cookie vote: %d %s", code, body)
	}
	assertNoPII(t, "vote response", body)
	votes, _ := st.ListVotes("")
	want := b.options(t).IDVerifier.VoterHash("visual-realism", idauth.VerifiedIdentity{Issuer: authIssuer, Subject: authSubject})
	if len(votes) != 1 || votes[0].VoterTier != runstore.VoterTierPublicPasskey || votes[0].Voter != want {
		t.Fatalf("cookie vote must persist the salted hash at public-passkey tier: %+v", votes)
	}

	code, h, body = call(t, "POST", ts.URL+"/api/v1/auth/logout", nil, withCookie(sess), origin(trustedOrigin))
	if code != 200 || h.Get("Cache-Control") != "no-store" || decode[map[string]any](t, body)["logged_out"] != true {
		t.Fatalf("logout: %d %s", code, body)
	}
	cleared := false
	for _, line := range h.Values("Set-Cookie") {
		if strings.HasPrefix(line, idauth.DefaultSessionCookieName+"=;") && strings.Contains(line, "Max-Age=0") && strings.Contains(line, "Path=/api/v1/") {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("logout must clear the session cookie: %v", h.Values("Set-Cookie"))
	}
}

func TestBFFCookieMutationsRequireTrustedOrigin(t *testing.T) {
	b := newBFF(t)
	st, ts := votingServer(t, b.options(t))
	sess := b.signIn(t, ts, authSubject)

	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, withCookie(sess))
	pairID := decode[pairResp](t, body).PairID
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil, withCookie(sess))
	chID := decode[challengeResp](t, body).ChallengeID

	for name, opts := range map[string][]reqOpt{
		"missing origin":   {withCookie(sess)},
		"untrusted origin": {withCookie(sess), origin("https://evil.com")},
		"lookalike origin": {withCookie(sess), origin("https://automagik.si.evil.com")},
		"null origin":      {withCookie(sess), origin("null")},
	} {
		if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, opts...); code != 403 {
			t.Fatalf("%s arena vote: want 403, got %d %s", name, code, body)
		}
		if code, _, body := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": chID, "guess": "ai"}, opts...); code != 403 {
			t.Fatalf("%s reality vote: want 403, got %d %s", name, code, body)
		}
		code, h, body := call(t, "POST", ts.URL+"/api/v1/auth/logout", nil, opts...)
		if code != 403 || len(h.Values("Set-Cookie")) != 0 {
			t.Fatalf("%s logout: want 403 without Set-Cookie, got %d %s", name, code, body)
		}
	}
	votes, _ := st.ListVotes("")
	rvs, _ := st.ListRealityVotes("")
	if len(votes) != 0 || len(rvs) != 0 {
		t.Fatalf("cross-site requests must not record votes: %d %d", len(votes), len(rvs))
	}
	// The refused requests did not consume the pair or challenge.
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, withCookie(sess), origin("https://realism.automagik.si")); code != 200 {
		t.Fatalf("same-site arena vote: %d %s", code, body)
	}
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": chID, "guess": "ai"}, withCookie(sess), origin(trustedOrigin)); code != 200 {
		t.Fatalf("same-site reality vote: %d %s", code, body)
	}
}

func TestBFFAndBearerShareOneVoterHash(t *testing.T) {
	b := newBFF(t)
	st, ts := votingServer(t, b.options(t))
	tok := b.passkey(t, authSubject)
	sess := b.signIn(t, ts, authSubject)

	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil, bearer(tok))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "A"}, bearer(tok)); code != 200 {
		t.Fatalf("bearer vote: %d %s", code, body)
	}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil, withCookie(sess))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "B"},
		withCookie(sess), origin(trustedOrigin)); code != 409 {
		t.Fatalf("same human via cookie must be 409, got %d %s", code, body)
	}

	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil, withCookie(sess))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": decode[challengeResp](t, body).ChallengeID, "guess": "ai"},
		withCookie(sess), origin(trustedOrigin)); code != 200 {
		t.Fatalf("cookie reality vote: %d %s", code, body)
	}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil, bearer(tok))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": decode[challengeResp](t, body).ChallengeID, "guess": "real"}, bearer(tok)); code != 409 {
		t.Fatalf("same human via bearer must be 409, got %d %s", code, body)
	}
	votes, _ := st.ListVotes("")
	rvs, _ := st.ListRealityVotes("")
	if len(votes) != 1 || len(rvs) != 1 {
		t.Fatalf("want one arena and one reality vote, got %d and %d", len(votes), len(rvs))
	}
}

func TestBFFBadSessionNeverDowngrades(t *testing.T) {
	b := newBFF(t)
	opts := b.options(t)
	opts.RequireVerifiedVotes = false
	st, ts := votingServer(t, opts)
	sess := b.signIn(t, ts, authSubject)
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	pairID := decode[pairResp](t, body).PairID

	tampered := *sess
	tampered.Value = sess.Value[:len(sess.Value)-6] + "AAAAAA"
	for name, c := range map[string]*http.Cookie{"tampered": &tampered, "garbage": {Name: idauth.DefaultSessionCookieName, Value: "x"}} {
		code, h, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, withCookie(c), origin(trustedOrigin))
		if code != 401 {
			t.Fatalf("%s session on vote: want 401, got %d %s", name, code, body)
		}
		if !strings.Contains(strings.Join(h.Values("Set-Cookie"), "\n"), idauth.DefaultSessionCookieName+"=;") {
			t.Fatalf("%s session: a rejected cookie should be cleared: %v", name, h.Values("Set-Cookie"))
		}
		if code, _, _ := call(t, "GET", ts.URL+"/api/v1/auth/me", nil, withCookie(c)); code != 401 {
			t.Fatalf("%s session on auth/me: want 401, got %d", name, code)
		}
		if code, _, _ := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, withCookie(c)); code != 401 {
			t.Fatalf("%s session on pair: want 401, got %d", name, code)
		}
	}

	// Precedence: a bad Authorization header is never rescued by a valid cookie.
	if code, _, _ := call(t, "GET", ts.URL+"/api/v1/auth/me", nil, withCookie(sess), rawAuth("Bearer bad")); code != 401 {
		t.Fatalf("valid cookie + bad bearer on auth/me: want 401, got %d", code)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, withCookie(sess), rawAuth("Bearer bad"), origin(trustedOrigin)); code != 401 {
		t.Fatalf("valid cookie + bad bearer on vote: want 401, got %d", code)
	}

	// Expired: past the session TTL the cookie is refused, not downgraded.
	b.offset.Store(int64((idauth.DefaultSessionTTL + time.Minute).Seconds()))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, withCookie(sess), origin(trustedOrigin)); code != 401 {
		t.Fatalf("expired session on vote: want 401, got %d %s", code, body)
	}
	if votes, _ := st.ListVotes(""); len(votes) != 0 {
		t.Fatalf("no vote may be recorded: %+v", votes)
	}
}

func TestBFFLoginFailures(t *testing.T) {
	b := newBFF(t)
	_, ts := votingServer(t, b.options(t))

	cb, flow := b.startLogin(t, ts, "", authSubject, []string{"whatsapp"})
	resp := rawGet(t, cb, withCookie(flow))
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 403 || decode[map[string]any](t, body)["error"] != "passkey_required" || cookieNamed(resp, idauth.DefaultSessionCookieName) != nil {
		t.Fatalf("non-passkey login: want 403 passkey_required without session, got %d %s", resp.StatusCode, body)
	}
	if c := cookieNamed(resp, idauth.DefaultFlowCookieName); c == nil || c.MaxAge != -1 {
		t.Fatal("failed callback must still clear the flow cookie")
	}

	resp = rawGet(t, ts.URL+"/api/v1/auth/callback?error=access_denied&error_description=%3Cb%3Epwned%3C%2Fb%3E")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 401 || bytes.Contains(body, []byte("pwned")) || decode[map[string]any](t, body)["error"] != "access_denied" {
		t.Fatalf("IdP error: %d %s", resp.StatusCode, body)
	}

	cb, _ = b.startLogin(t, ts, "", authSubject, []string{"webauthn"})
	_, otherFlow := b.startLogin(t, ts, "", authSubject, []string{"webauthn"})
	if resp := rawGet(t, cb, withCookie(otherFlow)); resp.StatusCode != 401 {
		t.Fatalf("state from another login: want 401, got %d", resp.StatusCode)
	}

	// Without OAuth configured the BFF routes answer 503 and logout still needs a trusted Origin.
	_, plain := votingServer(t, server.Options{})
	if resp := rawGet(t, plain.URL+"/api/v1/auth/login"); resp.StatusCode != 503 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unconfigured login: %d", resp.StatusCode)
	}
	resp = rawGet(t, plain.URL+"/api/v1/auth/callback?code=x&state=y")
	if c := cookieNamed(resp, idauth.DefaultFlowCookieName); resp.StatusCode != 503 || c == nil || c.MaxAge != -1 {
		t.Fatalf("unconfigured callback: %d %+v", resp.StatusCode, c)
	}
	if code, _, _ := call(t, "POST", plain.URL+"/api/v1/auth/logout", nil); code != 403 {
		t.Fatalf("unconfigured logout without Origin: want 403, got %d", code)
	}
	if code, _, _ := call(t, "POST", plain.URL+"/api/v1/auth/logout", nil, origin(trustedOrigin)); code != 200 {
		t.Fatalf("unconfigured logout: want 200, got %d", code)
	}
	if code, _, _ := call(t, "GET", plain.URL+"/api/v1/auth/logout", nil, origin(trustedOrigin)); code != 405 {
		t.Fatalf("GET logout: want 405, got %d", code)
	}
	// Session cookies are ignored entirely when OAuth is off: votes stay unverified.
	_, _, body = call(t, "GET", plain.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	if code, _, body := call(t, "POST", plain.URL+"/api/v1/arena/vote", map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "A"},
		withCookie(&http.Cookie{Name: idauth.DefaultSessionCookieName, Value: "x"})); code != 200 {
		t.Fatalf("cookie without OAuth: %d %s", code, body)
	}
}
