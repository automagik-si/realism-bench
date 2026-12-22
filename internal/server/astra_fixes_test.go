package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/arena"
	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// Fixes for the independent review of 1ff3682c.

func clearsVoterCookie(h http.Header) bool {
	return strings.Contains(strings.Join(h.Values("Set-Cookie"), "\n"), idauth.DefaultSessionCookieName+"=;")
}

func TestManifestAssetRangeNotSatisfiableKeepsNoStore(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	p := getPair(t, ts, "natural-voice", "?lang=pt&voter=client-1")
	code, h, _ := getNoRedirect(t, ts.URL+p.SideA.AssetURL, rawHeader("Range", "bytes=999999-"))
	if code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("want 416, got %d", code)
	}
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("416 must keep no-store and nosniff: %v", h)
	}
}

func TestManifestVoteAfterUnterminatedLedgerRecord(t *testing.T) {
	b := newBFF(t)
	st, ts := arenaServer(t, b.options(t))
	path := filepath.Join(st.Root, "arenas", "natural-voice", arena.LedgerFile)
	seeded, _ := json.Marshal(arena.VoteRecord{
		ID: "seed", ArenaID: "natural-voice", ItemID: "pt-gate-01", Lang: "pt-BR",
		SystemA: "voice-sys-alpha", SystemB: "voice-sys-gamma", Outcome: "A",
		Voter: voterHash("natural-voice", otherSubject), VoterTier: runstore.VoterTierPublicPasskey,
		CreatedAt: time.Unix(1_800_000_000, 0).UTC(),
	})
	if err := os.WriteFile(path, seeded, 0o600); err != nil { // no trailing newline
		t.Fatal(err)
	}
	ballots := func() int {
		t.Helper()
		code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/leaderboard?tier=all", nil)
		if code != 200 {
			t.Fatalf("leaderboard: %d %s", code, body)
		}
		return decode[struct {
			BallotCount int `json:"ballot_count"`
		}](t, body).BallotCount
	}
	if n := ballots(); n != 1 {
		t.Fatalf("seeded ballot: want 1, got %d", n)
	}
	tok := b.passkey(t, authSubject)
	p := getPair(t, ts, "natural-voice", "?lang=pt", bearer(tok))
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": p.PairID, "outcome": "B"}, bearer(tok)); code != 200 {
		t.Fatalf("vote: %d %s", code, body)
	}
	if n := ballots(); n != 2 {
		t.Fatalf("both ballots must count: want 2, got %d", n)
	}
	if votes := readLedger(t, st, "natural-voice"); len(votes) != 2 {
		t.Fatalf("ledger must hold two records: %+v", votes)
	}
	// Both verified humans have judged the one PT matchup: the duplicate check sees both ballots.
	for _, sub := range []string{otherSubject, authSubject} {
		tok := b.passkey(t, sub)
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/pair?lang=pt", nil, bearer(tok))
		if pr := decode[maPair](t, body); pr.Available || !pr.AllDone {
			t.Fatalf("%s already judged pt: %s", sub, body)
		}
		anon := getPair(t, ts, "natural-voice", "?lang=pt&voter=x")
		if code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": anon.PairID, "outcome": "A"}, bearer(tok)); code != 409 {
			t.Fatalf("%s second vote: want 409, got %d %s", sub, code, body)
		}
	}
}

func TestManifestAllTierPerSystemDistinctVoters(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	for i, out := range []string{"A", "B", "tie"} {
		p := getPair(t, ts, "natural-voice", "?lang=pt&voter=fetch-"+string(rune('a'+i)))
		if code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": p.PairID, "outcome": out, "voter": "solo"}); code != 200 {
			t.Fatalf("vote: %d %s", code, body)
		}
	}
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/leaderboard?tier=all&lang=pt", nil)
	lb := decode[struct {
		BallotCount    int `json:"ballot_count"`
		DistinctVoters int `json:"distinct_voters"`
		Systems        []struct {
			SystemKey      string `json:"system_key"`
			Votes          int    `json:"votes"`
			DistinctVoters int    `json:"distinct_voters"`
		} `json:"systems"`
	}](t, body)
	if lb.BallotCount != 3 || lb.DistinctVoters != 1 || len(lb.Systems) != 2 {
		t.Fatalf("leaderboard: %s", body)
	}
	for _, s := range lb.Systems {
		if s.Votes != 3 || s.DistinctVoters != 1 {
			t.Fatalf("row %s: want 3 votes from 1 voter: %s", s.SystemKey, body)
		}
	}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/receipt?tier=all&lang=pt", nil)
	var doc struct {
		BallotCount         int             `json:"ballot_count"`
		DistinctVotersTotal int             `json:"distinct_voters_total"`
		Receipt             json.RawMessage `json:"receipt"`
		ReceiptSHA256       string          `json:"receipt_sha256"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	var rec struct {
		DistinctVoters map[string]int `json:"DistinctVoters"`
	}
	if err := json.Unmarshal(doc.Receipt, &rec); err != nil {
		t.Fatal(err)
	}
	if doc.BallotCount != 3 || doc.DistinctVotersTotal != 1 || len(rec.DistinctVoters) != 2 {
		t.Fatalf("receipt: %s", body)
	}
	for sys, n := range rec.DistinctVoters {
		if n != 1 {
			t.Fatalf("receipt %s distinct voters: want 1, got %d", sys, n)
		}
	}
	sum := sha256.Sum256(doc.Receipt)
	if doc.ReceiptSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("receipt_sha256 must hash the emitted receipt: %s", body)
	}
}

func TestManifestInvalidCookieIs401BeforeOriginCheck(t *testing.T) {
	b := newBFF(t)
	opts := b.options(t)
	opts.RequireVerifiedVotes = false
	st, ts := arenaServer(t, opts)
	sess := b.signIn(t, ts, authSubject)
	p := getPair(t, ts, "natural-voice", "?lang=pt&voter=x")
	vote := func(opts ...reqOpt) (int, http.Header, []byte) {
		return call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": p.PairID, "outcome": "A"}, opts...)
	}

	// A valid cookie without a trusted Origin is a CSRF refusal: 403, cookie kept, nothing recorded.
	for name, o := range map[string][]reqOpt{
		"missing origin": {withCookie(sess)},
		"null origin":    {withCookie(sess), origin("null")},
		"hostile origin": {withCookie(sess), origin("https://evil.com")},
	} {
		code, h, body := vote(o...)
		if code != 403 || clearsVoterCookie(h) {
			t.Fatalf("%s vote: want 403 without clearing the cookie, got %d %v %s", name, code, h.Values("Set-Cookie"), body)
		}
		code, h, body = call(t, "POST", ts.URL+"/api/v1/auth/logout", nil, o...)
		if code != 403 || len(h.Values("Set-Cookie")) != 0 {
			t.Fatalf("%s logout: want 403 without Set-Cookie, got %d %s", name, code, body)
		}
	}

	tampered := *sess
	tampered.Value = sess.Value[:len(sess.Value)-6] + "AAAAAA"
	bad := map[string][]reqOpt{
		"tampered":  {withCookie(&tampered)},
		"malformed": {withCookie(&http.Cookie{Name: idauth.DefaultSessionCookieName, Value: "x"})},
		"duplicate": {withCookie(sess), withCookie(sess)},
	}
	for name, o := range bad {
		for _, withOrigin := range []bool{false, true} {
			opts := o
			if withOrigin {
				opts = append(append([]reqOpt{}, o...), origin(trustedOrigin))
			}
			code, h, body := vote(opts...)
			if code != 401 || !clearsVoterCookie(h) {
				t.Fatalf("%s cookie (origin=%v): want 401 + cleared cookie, got %d %v %s", name, withOrigin, code, h.Values("Set-Cookie"), body)
			}
		}
	}

	// Expired: past the session TTL, with and without Origin.
	b.offset.Store(int64((idauth.DefaultSessionTTL + time.Minute).Seconds()))
	for _, o := range [][]reqOpt{{withCookie(sess)}, {withCookie(sess), origin(trustedOrigin)}} {
		code, h, body := vote(o...)
		if code != 401 || !clearsVoterCookie(h) {
			t.Fatalf("expired cookie: want 401 + cleared cookie, got %d %v %s", code, h.Values("Set-Cookie"), body)
		}
	}
	if votes := readLedger(t, st, "natural-voice"); len(votes) != 0 {
		t.Fatalf("no vote may be recorded: %+v", votes)
	}
}
