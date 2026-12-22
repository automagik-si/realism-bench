package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func clearsSession(h http.Header) bool {
	for _, line := range h.Values("Set-Cookie") {
		if strings.HasPrefix(line, idauth.DefaultSessionCookieName+"=;") && strings.Contains(line, "Max-Age=0") {
			return true
		}
	}
	return false
}

// A session cookie that r.Cookie would skip (invalid syntax) or silently pick the first of
// (duplicates) is refused with 401 and cleared, never treated as absent and downgraded.
func TestMalformedOrAmbiguousSessionCookieNeverDowngrades(t *testing.T) {
	b := newBFF(t)
	opts := b.options(t)
	opts.RequireVerifiedVotes = false
	st, ts := votingServer(t, opts)
	sess := b.signIn(t, ts, authSubject)
	n := idauth.DefaultSessionCookieName

	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	pairID := decode[pairResp](t, body).PairID
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil)
	chID := decode[challengeResp](t, body).ChallengeID
	if pairID == "" || chID == "" {
		t.Fatal("seeded pair and challenge expected")
	}

	headers := map[string]string{
		"quoted with semicolon":   n + `="bad;val"`,
		"quoted valid session":    n + `="` + sess.Value + `"`,
		"invalid char":            n + "=bad,val",
		"inner space":             n + "=bad val",
		"empty value":             n + "=",
		"bare name":               n,
		"duplicate garbage":       n + "=a; " + n + "=b",
		"duplicate valid+garbage": n + "=" + sess.Value + "; " + n + "=garbage",
		"duplicate garbage+valid": "x=1; " + n + "=garbage; " + n + "=" + sess.Value,
		"duplicate both valid":    n + "=" + sess.Value + "; " + n + "=" + sess.Value,
	}
	for name, cookie := range headers {
		c := rawHeader("Cookie", cookie)
		code, h, body := call(t, "GET", ts.URL+"/api/v1/auth/me", nil, c)
		if code != 401 || !clearsSession(h) {
			t.Fatalf("%s auth/me: want 401 + cleared cookie, got %d %s %v", name, code, body, h.Values("Set-Cookie"))
		}
		code, h, body = call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, c, origin(trustedOrigin))
		if code != 401 || !clearsSession(h) {
			t.Fatalf("%s arena vote: want 401 + cleared cookie, got %d %s", name, code, body)
		}
		code, h, body = call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": chID, "guess": "ai"}, c, origin(trustedOrigin))
		if code != 401 || !clearsSession(h) {
			t.Fatalf("%s reality vote: want 401 + cleared cookie, got %d %s", name, code, body)
		}
		if code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil, c); code != 401 {
			t.Fatalf("%s pair: want 401, got %d %s", name, code, body)
		}
	}
	votes, _ := st.ListVotes("")
	rvs, _ := st.ListRealityVotes("")
	if len(votes) != 0 || len(rvs) != 0 {
		t.Fatalf("no vote may be recorded: %d arena, %d reality", len(votes), len(rvs))
	}

	// Unrelated cookies alone are absent, and a single valid session among them still works.
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pairID, "outcome": "A"}, rawHeader("Cookie", "a=1; lmark_voterx=2")); code != 200 {
		t.Fatalf("unrelated cookies must stay anonymous: %d %s", code, body)
	}
	if code, _, body := call(t, "GET", ts.URL+"/api/v1/auth/me", nil, rawHeader("Cookie", "a=1; "+n+"="+sess.Value+"; b=2")); code != 200 {
		t.Fatalf("one valid session among other cookies: %d %s", code, body)
	}
}

// A session sealed by an OAuth client with another client ID (same salt and issuer) is refused.
func TestSessionFromAnotherClientIDIsRefused(t *testing.T) {
	b := newBFF(t)
	_, ts := votingServer(t, b.options(t))
	sess := b.signIn(t, ts, authSubject)

	opts := b.options(t)
	moved, err := idauth.NewOAuthClient(idauth.OAuthConfig{
		Verifier: opts.IDVerifier, ClientID: authAudience, ClientSecret: bffClientSecret,
		RedirectURI: bffRedirectURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	opts.OAuth = moved
	_, ts2 := votingServer(t, opts)
	if code, h, body := call(t, "GET", ts2.URL+"/api/v1/auth/me", nil, withCookie(sess)); code != 401 || !clearsSession(h) {
		t.Fatalf("session for another client id: want 401 + cleared cookie, got %d %s", code, body)
	}
}

func TestVoteInputLimits(t *testing.T) {
	st, ts := votingServer(t, server.Options{})
	long := strings.Repeat("x", 257)
	edge := strings.Repeat("x", 256)

	newPair := func() string {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil)
		return decode[pairResp](t, body).PairID
	}
	newChallenge := func() string {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil)
		return decode[challengeResp](t, body).ChallengeID
	}

	for name, body := range map[string]map[string]any{
		"long voter":   {"pair_id": newPair(), "outcome": "A", "voter": long},
		"long pair_id": {"pair_id": long, "outcome": "A"},
	} {
		if code, _, b := call(t, "POST", ts.URL+"/api/v1/arena/vote", body); code != 400 {
			t.Fatalf("arena %s: want 400, got %d %s", name, code, b)
		}
	}
	for name, body := range map[string]map[string]any{
		"long voter":        {"challenge_id": newChallenge(), "guess": "ai", "voter": long},
		"long giveaway_cue": {"challenge_id": newChallenge(), "guess": "ai", "giveaway_cue": long},
		"long challenge_id": {"challenge_id": long, "guess": "ai"},
	} {
		if code, _, b := call(t, "POST", ts.URL+"/api/v1/reality/vote", body); code != 400 {
			t.Fatalf("reality %s: want 400, got %d %s", name, code, b)
		}
	}
	huge := strings.Repeat("y", 17<<10)
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": newPair(), "outcome": "A", "pad": huge}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized arena body: want 413, got %d %s", code, b)
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": newChallenge(), "guess": "ai", "pad": huge}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized reality body: want 413, got %d %s", code, b)
	}
	if votes, _ := st.ListVotes(""); len(votes) != 0 {
		t.Fatalf("rejected votes must not be recorded: %+v", votes)
	}

	// Exactly at the limit is fine.
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": newPair(), "outcome": "A", "voter": edge}); code != 200 {
		t.Fatalf("256-byte voter: %d %s", code, b)
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": newChallenge(), "guess": "ai", "voter": edge, "giveaway_cue": edge}); code != 200 {
		t.Fatalf("256-byte reality fields: %d %s", code, b)
	}
}

// A record longer than bufio.Scanner's 64 KiB default, written by an older server, must not
// brick the ledger: later duplicate checks still read every record.
func TestHugeLedgerLineKeepsDuplicateChecksWorking(t *testing.T) {
	p := newIDP(t)
	st, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t)})
	big := strings.Repeat("z", 100<<10)
	if err := st.AppendVote(runstore.VoteRecord{ID: "legacy", Task: "dusk-regatta", Outcome: "A", Voter: big}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendRealityVote(runstore.RealityVote{ID: "legacy", Task: "solo-clip", Guess: "ai", GiveawayCue: big}); err != nil {
		t.Fatal(err)
	}
	tok := p.passkey(t, authSubject)
	pair := func() string {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil, bearer(tok))
		return decode[pairResp](t, body).PairID
	}
	challenge := func() string {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil, bearer(tok))
		return decode[challengeResp](t, body).ChallengeID
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pair(), "outcome": "A"}, bearer(tok)); code != 200 {
		t.Fatalf("first verified arena vote: %d %s", code, b)
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pair(), "outcome": "B"}, bearer(tok)); code != 409 {
		t.Fatalf("duplicate verified arena vote after a huge line: want 409, got %d %s", code, b)
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": challenge(), "guess": "ai"}, bearer(tok)); code != 200 {
		t.Fatalf("first verified reality vote: %d %s", code, b)
	}
	if code, _, b := call(t, "POST", ts.URL+"/api/v1/reality/vote", map[string]any{"challenge_id": challenge(), "guess": "real"}, bearer(tok)); code != 409 {
		t.Fatalf("duplicate verified reality vote after a huge line: want 409, got %d %s", code, b)
	}
	if code, _, b := call(t, "GET", ts.URL+"/api/v1/leaderboard?vote_tier=all", nil); code != 200 {
		t.Fatalf("leaderboard with a huge line: %d %s", code, b)
	}
}

func TestLeaderboardPropagatesLedgerReadErrors(t *testing.T) {
	for _, which := range []string{"arena", "reality"} {
		st, ts := votingServer(t, server.Options{})
		path := st.VotesPath()
		if which == "reality" {
			path = st.RealityVotesPath()
		}
		// A directory where the ledger file belongs opens fine but fails on read.
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		code, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard", nil)
		if code != 500 {
			t.Fatalf("%s ledger read error: want 500, got %d %s", which, code, body)
		}
		if strings.Contains(string(body), st.Root) {
			t.Fatalf("%s: error must not leak the store path: %s", which, body)
		}
	}
	_, ts := votingServer(t, server.Options{})
	if code, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard", nil); code != 200 {
		t.Fatalf("missing ledgers are empty, not an error: %d %s", code, body)
	}
}

func TestPairAndChallengeAreNotCacheable(t *testing.T) {
	_, ts := votingServer(t, server.Options{})
	for _, path := range []string{"/api/v1/arena/pair?task=dusk-regatta", "/api/v1/reality/next?task=solo-clip"} {
		code, h, body := call(t, "GET", ts.URL+path, nil)
		if code != 200 || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: want 200 with Cache-Control no-store, got %d %q %s", path, code, h.Get("Cache-Control"), body)
		}
	}
	// Auth failures on these routes are no-store too.
	code, h, _ := call(t, "GET", ts.URL+"/api/v1/arena/pair", nil, rawAuth("Bearer x"))
	if code != 401 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("pair auth failure: %d %q", code, h.Get("Cache-Control"))
	}
}

// postRaw POSTs body as-is. With chunked set the request carries no Content-Length, so the
// server only learns the size while reading.
func postRaw(t *testing.T, url string, body []byte, chunked bool) (int, []byte) {
	t.Helper()
	var rd io.Reader = bytes.NewReader(body)
	if chunked {
		rd = io.MultiReader(bytes.NewReader(body)) // hides the length from net/http
	}
	req, err := http.NewRequest("POST", url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if chunked {
		req.ContentLength = -1
	} else if req.ContentLength != int64(len(body)) {
		t.Fatalf("want known Content-Length %d, got %d", len(body), req.ContentLength)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if chunked && resp.Request.ContentLength != -1 {
		t.Fatalf("expected an unknown-length request")
	}
	return resp.StatusCode, out
}

// padJSON marshals v and pads it with trailing spaces (valid JSON whitespace) to exactly n bytes.
func padJSON(t *testing.T, v any, n int) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > n {
		t.Fatalf("payload %d bytes exceeds %d", len(b), n)
	}
	return append(b, bytes.Repeat([]byte(" "), n-len(b))...)
}

// The vote body limit counts every byte, trailing whitespace included, with or without a
// Content-Length, and nothing but whitespace may follow the JSON value.
func TestVoteBodyLimitCountsWholeBody(t *testing.T) {
	const limit = 16 << 10
	st, ts := votingServer(t, server.Options{})
	ledger := func() (int, int) {
		votes, err := st.ListVotes("")
		if err != nil {
			t.Fatal(err)
		}
		rvs, err := st.ListRealityVotes("")
		if err != nil {
			t.Fatal(err)
		}
		return len(votes), len(rvs)
	}
	endpoints := []struct {
		name, path string
		body       func() map[string]any
	}{
		{"arena", "/api/v1/arena/vote", func() map[string]any {
			_, _, b := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta&allow_repeats=1", nil)
			return map[string]any{"pair_id": decode[pairResp](t, b).PairID, "outcome": "A"}
		}},
		{"reality", "/api/v1/reality/vote", func() map[string]any {
			_, _, b := call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip&allow_repeats=1", nil)
			return map[string]any{"challenge_id": decode[challengeResp](t, b).ChallengeID, "guess": "ai"}
		}},
	}
	for _, ep := range endpoints {
		for _, chunked := range []bool{false, true} {
			name := fmt.Sprintf("%s chunked=%v", ep.name, chunked)

			a0, r0 := ledger()
			code, out := postRaw(t, ts.URL+ep.path, padJSON(t, ep.body(), limit+1), chunked)
			if code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s: %d-byte body: want 413, got %d %s", name, limit+1, code, out)
			}
			if a, r := ledger(); a != a0 || r != r0 {
				t.Fatalf("%s: oversized vote changed the ledger: arena %d->%d, reality %d->%d", name, a0, a, r0, r)
			}

			code, out = postRaw(t, ts.URL+ep.path, padJSON(t, ep.body(), limit), chunked)
			if code != http.StatusOK {
				t.Fatalf("%s: %d-byte body: want 200, got %d %s", name, limit, code, out)
			}
			if a, r := ledger(); a+r != a0+r0+1 {
				t.Fatalf("%s: accepted vote must be recorded once: arena %d->%d, reality %d->%d", name, a0, a, r0, r)
			}

			for _, trailer := range []string{" {}", "x", " null", "}"} {
				a0, r0 = ledger()
				b, err := json.Marshal(ep.body())
				if err != nil {
					t.Fatal(err)
				}
				code, out = postRaw(t, ts.URL+ep.path, append(b, trailer...), chunked)
				if code != http.StatusBadRequest {
					t.Fatalf("%s: trailing %q: want 400, got %d %s", name, trailer, code, out)
				}
				if a, r := ledger(); a != a0 || r != r0 {
					t.Fatalf("%s: trailing %q changed the ledger", name, trailer)
				}
			}
		}
	}
}
