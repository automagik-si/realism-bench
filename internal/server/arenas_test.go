package server_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/arena"
	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// Secrets a blind pair must never show.
var voiceSecrets = []string{
	"voice-sys-alpha", "voice-sys-beta", "voice-sys-gamma",
	"VoiceCo/alpha-tts", "VoiceCo/beta-tts", "VoiceCo/gamma-tts",
	"recipe-alpha-7", "recipe-beta-7", "recipe-gamma-7",
	"__c1.opus", "__c2.opus", "clips/", "system_key", "audio_file", "recipe_id", `"model"`,
}

func maWrite(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func maManifest(t *testing.T, root, id string, m map[string]any) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	maWrite(t, filepath.Join(root, "arenas", id, "manifest.json"), raw)
}

func clipBytes(item, sys string) []byte {
	return []byte("OggS\x00\x02" + strings.Repeat(item+"/"+sys+";", 8))
}

func textArena(id string) map[string]any {
	return map[string]any{
		"schema_version": "arena-manifest.v1", "arena_id": id, "title": "Plain Clarity", "modality": "text_ab",
		"items": []map[string]any{{
			"item_id": "tax-01", "lang": "en", "prompt_text": "explain a tax bracket",
			"candidates": []map[string]any{
				{"system_key": "text-sys-one", "model": "TextCo/one", "response_text": "A bracket is a range."},
				{"system_key": "text-sys-two", "model": "TextCo/two", "response_text": "Think of floors in a building."},
			},
		}},
	}
}

// seedArenas writes natural-voice (EN + PT-BR audio), plain-clarity (text), live-app-craft
// (sandboxed HTML) and spare-arena (text, not in a voter session's arena list).
func seedArenas(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "arenas", "natural-voice")
	var items []map[string]any
	for _, it := range []struct {
		id, lang string
		sys      []string
	}{
		{"en-gate-01", "en", []string{"alpha", "beta"}},
		{"en-gate-02", "en", []string{"alpha", "beta"}},
		{"pt-gate-01", "pt-BR", []string{"alpha", "gamma"}},
	} {
		var cands []map[string]any
		for i, s := range it.sys {
			clip := "clips/" + it.id + "__c" + string(rune('1'+i)) + ".opus"
			maWrite(t, filepath.Join(dir, clip), clipBytes(it.id, s))
			cands = append(cands, map[string]any{
				"system_key": "voice-sys-" + s, "model": "VoiceCo/" + s + "-tts", "recipe_id": "recipe-" + s + "-7",
				"audio_file": clip, "transcript": "soft yolk takes six minutes", "duration_ms": 4200,
			})
		}
		items = append(items, map[string]any{
			"item_id": it.id, "lang": it.lang, "prompt_text": "how long should i boil an egg for a soft yolk",
			"context_label": "Voice reply · Neutral helpful tone", "candidates": cands,
		})
	}
	maManifest(t, root, "natural-voice", map[string]any{
		"schema_version": "voice-arena-manifest.v1", "arena_id": "natural-voice",
		"title": "Natural Human Voice (EN + PT-BR)", "items": items,
	})
	maManifest(t, root, "plain-clarity", textArena("plain-clarity"))
	spare := textArena("spare-arena")
	spare["title"] = "Spare"
	maManifest(t, root, "spare-arena", spare)

	web := filepath.Join(root, "arenas", "live-app-craft")
	maWrite(t, filepath.Join(web, "apps", "a.html"), []byte("<!doctype html><title>a</title><script>1</script>"))
	maWrite(t, filepath.Join(web, "apps", "b.html"), []byte("<!doctype html><title>b</title>"))
	maManifest(t, root, "live-app-craft", map[string]any{
		"schema_version": "arena-manifest.v1", "arena_id": "live-app-craft", "title": "Live App Craft", "modality": "sandboxed_web_ab",
		"items": []map[string]any{{
			"item_id": "todo", "lang": "en", "prompt_text": "build a todo app",
			"candidates": []map[string]any{
				{"system_key": "web-a", "model": "WebCo/a", "asset_file": "apps/a.html"},
				{"system_key": "web-b", "model": "WebCo/b", "asset_file": "apps/b.html"},
			},
		}},
	})
}

func arenaServer(t *testing.T, opts server.Options) (*runstore.Store, *httptest.Server) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedRun(t, st, "dusk-regatta", "demo", "agy", "model-alpha", 60, 88)
	seedRun(t, st, "dusk-regatta", "alice", "dsh", "model-beta", 58, 84)
	seedArenas(t, st.Root)
	opts.Store = st
	srv := server.New(opts)
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return st, ts
}

type maSide struct {
	AssetURL     string `json:"asset_url"`
	ResponseText string `json:"response_text"`
}

type maPair struct {
	Available bool   `json:"available"`
	AllDone   bool   `json:"all_done"`
	PairID    string `json:"pair_id"`
	ItemID    string `json:"item_id"`
	Lang      string `json:"lang"`
	SideA     maSide `json:"side_a"`
	SideB     maSide `json:"side_b"`
}

func getPair(t *testing.T, ts *httptest.Server, arenaID, query string, opts ...reqOpt) maPair {
	t.Helper()
	code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/"+arenaID+"/pair"+query, nil, opts...)
	p := decode[maPair](t, body)
	if code != 200 || !p.Available || p.PairID == "" {
		t.Fatalf("pair %s%s: %d %s", arenaID, query, code, body)
	}
	return p
}

func readLedger(t *testing.T, st *runstore.Store, arenaID string) []arena.VoteRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(st.Root, "arenas", arenaID, "votes.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []arena.VoteRecord
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) > 0 {
			out = append(out, decode[arena.VoteRecord](t, line))
		}
	}
	return out
}

func getNoRedirect(t *testing.T, url string, opts ...reqOpt) (int, http.Header, []byte) {
	t.Helper()
	resp := rawGet(t, url, opts...)
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body
}

type maList struct {
	Arenas []struct {
		ArenaID     string   `json:"arena_id"`
		Title       string   `json:"title"`
		Modality    string   `json:"modality"`
		Status      string   `json:"status"`
		Langs       []string `json:"langs"`
		ItemCount   int      `json:"item_count"`
		SystemCount int      `json:"system_count"`
		Verified    *int     `json:"verified_votes"`
		Unverified  *int     `json:"unverified_votes"`
	} `json:"arenas"`
}

func TestArenasListsBuiltInAndManifestArenas(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas", nil)
	if code != 200 {
		t.Fatalf("list: %d %s", code, body)
	}
	resp := decode[maList](t, body)
	ids := []string{}
	for _, a := range resp.Arenas {
		ids = append(ids, a.ArenaID)
		if a.Verified == nil || a.Unverified == nil || a.Status != "live" {
			t.Fatalf("summary fields missing: %s", body)
		}
	}
	if got := strings.Join(ids, ","); got != "visual-realism,live-app-craft,natural-voice,plain-clarity,spare-arena" {
		t.Fatalf("arenas %q", got)
	}
	vr, nv := resp.Arenas[0], resp.Arenas[2]
	if vr.ItemCount != 1 || vr.SystemCount != 2 || vr.Modality != "video_ab" {
		t.Fatalf("visual-realism summary: %+v", vr)
	}
	if nv.Modality != "audio_ab" || nv.ItemCount != 3 || nv.SystemCount != 3 || strings.Join(nv.Langs, ",") != "en,pt-br" || nv.Title != "Natural Human Voice (EN + PT-BR)" {
		t.Fatalf("natural-voice summary: %+v", nv)
	}
	for _, s := range voiceSecrets[:9] {
		if bytes.Contains(body, []byte(s)) {
			t.Fatalf("arena list leaks %q", s)
		}
	}
}

func TestManifestPairIsStrictlyBlind(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	for _, q := range []string{"", "?lang=en", "?lang=pt", "?lang=PT-BR&voter=v1"} {
		code, h, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/pair"+q, nil)
		if code != 200 || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("pair%s: %d %q", q, code, h.Get("Cache-Control"))
		}
		var hdrs strings.Builder
		for k, v := range h {
			hdrs.WriteString(k + ": " + strings.Join(v, ",") + "\n")
		}
		for _, s := range voiceSecrets {
			if bytes.Contains(body, []byte(s)) || strings.Contains(hdrs.String(), s) {
				t.Fatalf("pair%s leaks %q: %s", q, s, body)
			}
		}
		p := decode[maPair](t, body)
		if !strings.HasPrefix(p.SideA.AssetURL, "/api/v1/arenas/natural-voice/asset/") || p.SideA.AssetURL == p.SideB.AssetURL {
			t.Fatalf("asset urls: %s", body)
		}
		if strings.HasPrefix(q, "?lang=p") && (p.Lang != "pt-br" || p.ItemID != "pt-gate-01") {
			t.Fatalf("lang filter: %s", body)
		}
	}
	// Text arenas carry the response text and no asset URL.
	p := getPair(t, ts, "plain-clarity", "")
	if p.SideA.AssetURL != "" || p.SideA.ResponseText == "" {
		t.Fatalf("text pair: %+v", p)
	}
	if code, _, _ := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/pair?lang=../x", nil); code != 400 {
		t.Fatalf("invalid lang: %d", code)
	}
	for _, path := range []string{"/api/v1/arenas/visual-realism/pair", "/api/v1/arenas/nope/pair", "/api/v1/arenas/natural-voice/nope"} {
		if code, _, _ := call(t, "GET", ts.URL+path, nil); code != 404 {
			t.Fatalf("%s: want 404, got %d", path, code)
		}
	}
}

func TestManifestAssetStreaming(t *testing.T) {
	st, ts := arenaServer(t, server.Options{})
	p := getPair(t, ts, "natural-voice", "?lang=pt&voter=client-1")
	want := map[string]bool{string(clipBytes("pt-gate-01", "alpha")): true, string(clipBytes("pt-gate-01", "gamma")): true}

	code, h, body := getNoRedirect(t, ts.URL+p.SideA.AssetURL)
	if code != 200 || !want[string(body)] {
		t.Fatalf("asset: %d %q", code, body)
	}
	for k, v := range map[string]string{
		"Content-Type": "audio/ogg", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Content-Disposition": "inline",
	} {
		if h.Get(k) != v {
			t.Fatalf("%s: want %q, got %q", k, v, h.Get(k))
		}
	}
	if h.Get("Last-Modified") != "" || h.Get("ETag") != "" || h.Get("Content-Security-Policy") != "" {
		t.Fatalf("asset must carry no Last-Modified/ETag (and no CSP for audio): %v", h)
	}
	for _, s := range voiceSecrets[:12] {
		for k, v := range h {
			if strings.Contains(strings.Join(v, ","), s) {
				t.Fatalf("asset header %s leaks %q", k, s)
			}
		}
	}

	code, h, part := getNoRedirect(t, ts.URL+p.SideB.AssetURL, rawHeader("Range", "bytes=2-9"))
	if code != http.StatusPartialContent || len(part) != 8 || !strings.HasPrefix(h.Get("Content-Range"), "bytes 2-9/") {
		t.Fatalf("range: %d %q %q", code, h.Get("Content-Range"), part)
	}
	code, _, again := getNoRedirect(t, ts.URL+p.SideB.AssetURL)
	if code != 200 || !bytes.Equal(again[2:10], part) {
		t.Fatal("replaying an open pair's asset must work and match the range")
	}

	token := p.SideA.AssetURL[strings.LastIndex(p.SideA.AssetURL, "/")+1:]
	for _, path := range []string{
		"/api/v1/arenas/plain-clarity/asset/" + token,
		"/api/v1/arenas/live-app-craft/asset/" + token,
		"/api/v1/arenas/natural-voice/asset/" + strings.Repeat("0", 32),
		"/api/v1/arenas/natural-voice/asset/not-a-token",
		"/api/v1/arenas/natural-voice/asset/../../runs",
		"/api/v1/arenas/natural-voice/asset/" + token + "/",
		"/api/v1/arenas/natural-voice/asset//" + token,
		"/api/v1/arenas//natural-voice/asset/" + token,
		"/api/v1/arenas/natural-voice/asset/%2e%2e/" + token,
		"/api/v1/arenas/natural-voice/../natural-voice/asset/" + token,
	} {
		code, h, _ := getNoRedirect(t, ts.URL+path)
		if code != 404 || h.Get("Location") != "" {
			t.Fatalf("%s: want an immediate 404, got %d %q", path, code, h.Get("Location"))
		}
	}

	code, _, body = call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": p.PairID, "outcome": "A", "voter": "client-1"})
	if code != 200 {
		t.Fatalf("vote: %d %s", code, body)
	}
	for _, u := range []string{p.SideA.AssetURL, p.SideB.AssetURL} {
		if code, _, _ := getNoRedirect(t, ts.URL+u); code != 404 {
			t.Fatalf("asset after vote: want 404, got %d", code)
		}
		if code, _, _ := getNoRedirect(t, ts.URL+u, rawHeader("Range", "bytes=0-1")); code != 404 {
			t.Fatalf("range after vote: want 404, got %d", code)
		}
	}
	votes := readLedger(t, st, "natural-voice")
	if len(votes) != 1 || votes[0].Voter != "client-1" || votes[0].VoterTier != runstore.VoterTierUnverified || votes[0].Lang != "pt-br" {
		t.Fatalf("ledger: %+v", votes)
	}

	// Sandboxed web candidates are HTML under a CSP sandbox.
	w := getPair(t, ts, "live-app-craft", "")
	code, h, body = getNoRedirect(t, ts.URL+w.SideA.AssetURL)
	csp := h.Get("Content-Security-Policy")
	if code != 200 || h.Get("Content-Type") != "text/html; charset=utf-8" || !strings.HasPrefix(string(body), "<!doctype html>") ||
		!strings.Contains(csp, "sandbox allow-scripts") || strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "default-src 'none'") ||
		h.Get("Content-Disposition") != "inline" {
		t.Fatalf("web asset: %d %v", code, h)
	}
}

func voterHash(arenaID, sub string) string {
	m := hmac.New(sha256.New, authSalt)
	m.Write([]byte(arenaID + ":" + authIssuer + ":" + sub))
	return hex.EncodeToString(m.Sum(nil))
}

func TestManifestVerifiedVotingBearerAndCookie(t *testing.T) {
	b := newBFF(t)
	st, ts := arenaServer(t, b.options(t))
	tok := b.passkey(t, authSubject)
	sess := b.signIn(t, ts, authSubject)

	// Two pairs for the one PT matchup, fetched by the same human via Bearer and via cookie.
	pb := getPair(t, ts, "natural-voice", "?lang=pt", bearer(tok))
	pc := getPair(t, ts, "natural-voice", "?lang=pt", withCookie(sess))
	if pb.ItemID != pc.ItemID {
		t.Fatal("expected one matchup")
	}
	code, h, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote",
		map[string]any{"pair_id": pb.PairID, "outcome": "B", "voter": "spoofed"}, bearer(tok))
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("bearer vote: %d %s", code, body)
	}
	assertNoPII(t, "vote response", body)
	vr := decode[struct {
		VoterTier string            `json:"voter_tier"`
		SideA     map[string]string `json:"side_a"`
		SideB     map[string]string `json:"side_b"`
	}](t, body)
	if vr.VoterTier != "public-passkey" || vr.SideA["system_key"] == "" || vr.SideA["model"] == "" || vr.SideA["recipe_id"] == "" || vr.SideB["system_key"] == "" {
		t.Fatalf("vote must reveal both sides after recording: %s", body)
	}
	want := voterHash("natural-voice", authSubject)
	if bytes.Contains(body, []byte(want)) {
		t.Fatal("vote response must not echo the voter hash")
	}

	code, _, body = call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote",
		map[string]any{"pair_id": pc.PairID, "outcome": "A"}, withCookie(sess), origin(trustedOrigin))
	if code != 409 {
		t.Fatalf("same human via cookie on the same matchup: want 409, got %d %s", code, body)
	}

	votes := readLedger(t, st, "natural-voice")
	if len(votes) != 1 || votes[0].Voter != want || votes[0].VoterTier != runstore.VoterTierPublicPasskey {
		t.Fatalf("ledger must hold the natural-voice HMAC: %+v", votes)
	}
	if want == voterHash("visual-realism", authSubject) || want != b.options(t).IDVerifier.VoterHash("natural-voice", idauth.VerifiedIdentity{Issuer: authIssuer, Subject: authSubject}) {
		t.Fatal("per-arena hashes must be unlinkable and match the verifier")
	}
	raw, _ := os.ReadFile(filepath.Join(st.Root, "arenas", "natural-voice", "votes.jsonl"))
	assertNoPII(t, "ledger", raw)
	if bytes.Contains(raw, []byte("spoofed")) || bytes.Contains(raw, []byte(voterHash("visual-realism", authSubject))) {
		t.Fatalf("ledger must hold only the per-arena hash: %s", raw)
	}

	// A verified voter's pair history is keyed by their hash: the PT matchup is done for both methods.
	for _, o := range []reqOpt{bearer(tok), withCookie(sess)} {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/pair?lang=pt&voter=someone-else", nil, o)
		if p := decode[maPair](t, body); p.Available || !p.AllDone {
			t.Fatalf("verified voter already judged pt: %s", body)
		}
	}

	// Cookie vote on a fresh matchup works with a trusted Origin and is refused cross-site.
	pe := getPair(t, ts, "natural-voice", "?lang=en", withCookie(sess))
	for name, opts := range map[string][]reqOpt{
		"missing origin": {withCookie(sess)},
		"hostile origin": {withCookie(sess), origin("https://evil.example")},
		"lookalike":      {withCookie(sess), origin("https://automagik.si.evil.example")},
	} {
		code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": pe.PairID, "outcome": "A"}, opts...)
		if code != 403 {
			t.Fatalf("%s: want 403, got %d %s", name, code, body)
		}
	}
	if code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": pe.PairID, "outcome": "A"},
		withCookie(sess), origin(trustedOrigin)); code != 200 {
		t.Fatalf("trusted cookie vote: %d %s", code, body)
	}
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": pe.PairID, "outcome": "A"},
		withCookie(sess), origin(trustedOrigin)); code != 409 {
		t.Fatalf("pair replay: want 409, got %d", code)
	}

	// A session sealed without this arena fails closed; malformed or bad credentials never downgrade.
	if code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/spare-arena/pair", nil, withCookie(sess)); code != 403 {
		t.Fatalf("session without spare-arena: want 403, got %d %s", code, body)
	}
	if code, _, _ := call(t, "GET", ts.URL+"/api/v1/arenas/spare-arena/pair", nil, bearer(tok)); code != 200 {
		t.Fatal("a bearer token can vote in any arena")
	}
	for name, o := range map[string]reqOpt{
		"garbage cookie":   rawHeader("Cookie", idauth.DefaultSessionCookieName+"=garbage"),
		"duplicate cookie": rawHeader("Cookie", idauth.DefaultSessionCookieName+"=a; "+idauth.DefaultSessionCookieName+"="+sess.Value),
		"empty cookie":     rawHeader("Cookie", idauth.DefaultSessionCookieName+"="),
	} {
		code, h, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/pair", nil, o)
		if code != 401 || !clearsSession(h) {
			t.Fatalf("%s pair: want 401 + clear, got %d %s", name, code, body)
		}
		code, h, body = call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": "x", "outcome": "A"}, o, origin(trustedOrigin))
		if code != 401 || !clearsSession(h) {
			t.Fatalf("%s vote: want 401 + clear, got %d %s", name, code, body)
		}
	}
	for _, auth := range []string{"Bearer not-a-jwt", "Basic abc", "Bearer"} {
		if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": "x", "outcome": "A"}, rawAuth(auth)); code != 401 {
			t.Fatalf("%q: want 401, got %d", auth, code)
		}
	}
}

func TestManifestVerifiedVoteRace(t *testing.T) {
	b := newBFF(t)
	st, ts := arenaServer(t, b.options(t))
	tok := b.passkey(t, otherSubject)
	const n = 12
	ids := make([]string, n)
	for i := range ids {
		ids[i] = getPair(t, ts, "natural-voice", "?lang=pt", bearer(tok)).PairID
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i], _, _ = call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote", map[string]any{"pair_id": ids[i], "outcome": "A"}, bearer(tok))
		}(i)
	}
	close(start)
	wg.Wait()
	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 409:
			conflict++
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	if ok != 1 || conflict != n-1 || len(readLedger(t, st, "natural-voice")) != 1 {
		t.Fatalf("want 1 success and %d conflicts, got %d and %d", n-1, ok, conflict)
	}
}

func TestManifestRequireVerifiedVotes(t *testing.T) {
	b := newBFF(t)
	opts := b.options(t)
	opts.RequireVerifiedVotes = true
	_, ts := arenaServer(t, opts)
	p := getPair(t, ts, "plain-clarity", "")
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arenas/plain-clarity/vote", map[string]any{"pair_id": p.PairID, "outcome": "A"}); code != 401 {
		t.Fatalf("anonymous vote with RequireVerifiedVotes: want 401, got %d", code)
	}
}

func TestManifestVoteBodyLimits(t *testing.T) {
	const limit = 16 << 10
	st, ts := arenaServer(t, server.Options{})
	url := ts.URL + "/api/v1/arenas/plain-clarity/vote"
	body := func() map[string]any {
		return map[string]any{"pair_id": getPair(t, ts, "plain-clarity", "").PairID, "outcome": "tie"}
	}
	for _, chunked := range []bool{false, true} {
		n0 := len(readLedger(t, st, "plain-clarity"))
		if code, out := postRaw(t, url, padJSON(t, body(), limit+1), chunked); code != 413 {
			t.Fatalf("chunked=%v %d bytes: want 413, got %d %s", chunked, limit+1, code, out)
		}
		if code, out := postRaw(t, url, padJSON(t, body(), limit), chunked); code != 200 {
			t.Fatalf("chunked=%v %d bytes: want 200, got %d %s", chunked, limit, code, out)
		}
		for _, trailer := range []string{" {}", "x", " null"} {
			raw, _ := json.Marshal(body())
			if code, out := postRaw(t, url, append(raw, trailer...), chunked); code != 400 {
				t.Fatalf("trailing %q: want 400, got %d %s", trailer, code, out)
			}
		}
		if got := len(readLedger(t, st, "plain-clarity")); got != n0+1 {
			t.Fatalf("only the in-limit vote may be recorded: %d -> %d", n0, got)
		}
	}
	for name, req := range map[string]map[string]any{
		"long voter":   {"pair_id": "x", "outcome": "A", "voter": strings.Repeat("v", 257)},
		"long pair_id": {"pair_id": strings.Repeat("p", 257), "outcome": "A"},
		"bad outcome":  {"pair_id": "x", "outcome": "C"},
	} {
		if code, _, body := call(t, "POST", url, req); code != 400 {
			t.Fatalf("%s: want 400, got %d %s", name, code, body)
		}
	}
	if code, _, _ := call(t, "POST", url, map[string]any{"pair_id": "unknown", "outcome": "A"}); code != 404 {
		t.Fatal("unknown pair: want 404")
	}
	if code, _, _ := call(t, "GET", url, nil); code != 405 {
		t.Fatal("GET vote: want 405")
	}
}

type maBoard struct {
	VoteTier        string `json:"vote_tier"`
	Lang            string `json:"lang"`
	Method          string `json:"method"`
	BallotCount     int    `json:"ballot_count"`
	DistinctVoters  int    `json:"distinct_voters"`
	VerifiedVotes   int    `json:"verified_votes"`
	UnverifiedVotes int    `json:"unverified_votes"`
	Systems         []struct {
		SystemKey      string   `json:"system_key"`
		Model          string   `json:"model"`
		Rating         *float64 `json:"rating"`
		RatingMethod   string   `json:"rating_method"`
		Votes          int      `json:"votes"`
		Wins           int      `json:"wins"`
		Losses         int      `json:"losses"`
		Ties           int      `json:"ties"`
		BothBad        int      `json:"both_bad"`
		WinRate        float64  `json:"win_rate"`
		WinRateCILow   float64  `json:"win_rate_ci_low"`
		WinRateCIHigh  float64  `json:"win_rate_ci_high"`
		DistinctVoters int      `json:"distinct_voters"`
	} `json:"systems"`
}

func TestManifestLeaderboardAndReceipt(t *testing.T) {
	b := newBFF(t)
	st, ts := arenaServer(t, b.options(t))
	vote := func(lang, outcome string, opts ...reqOpt) {
		t.Helper()
		p := getPair(t, ts, "natural-voice", "?lang="+lang+"&voter=client-anon", opts...)
		if code, _, body := call(t, "POST", ts.URL+"/api/v1/arenas/natural-voice/vote",
			map[string]any{"pair_id": p.PairID, "outcome": outcome, "voter": "client-anon"}, opts...); code != 200 {
			t.Fatalf("vote: %d %s", code, body)
		}
	}
	subs := []string{authSubject, otherSubject, "subject-third-private"}
	for _, sub := range subs {
		tok := b.passkey(t, sub)
		vote("en", "A", bearer(tok))
		vote("en", "tie", bearer(tok))
		vote("pt", "B", bearer(tok))
	}
	vote("en", "both_bad") // unverified
	vote("pt", "A")        // unverified

	board := func(q string) (int, maBoard, []byte) {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/leaderboard"+q, nil)
		if code != 200 {
			return code, maBoard{}, body
		}
		return code, decode[maBoard](t, body), body
	}
	_, def, _ := board("")
	if def.VoteTier != "public-passkey" || def.BallotCount != 9 || def.VerifiedVotes != 9 || def.UnverifiedVotes != 2 || def.DistinctVoters != 3 {
		t.Fatalf("default tier with a verifier is public-passkey: %+v", def)
	}
	_, pub, _ := board("?tier=public-passkey")
	_, all, _ := board("?tier=all")
	_, viaVoteTier, _ := board("?vote_tier=all")
	if pub.BallotCount != 9 || all.BallotCount != 11 || all.VoteTier != "all" || viaVoteTier.BallotCount != 11 {
		t.Fatalf("tier separation: pub %d all %d vote_tier %d", pub.BallotCount, all.BallotCount, viaVoteTier.BallotCount)
	}
	for _, s := range pub.Systems {
		if s.Votes > 0 {
			if s.Rating == nil || (s.RatingMethod != "bradley-terry" && s.RatingMethod != "elo") {
				t.Fatalf("rated system: %+v", s)
			}
			if !(s.WinRateCILow <= s.WinRate && s.WinRate <= s.WinRateCIHigh) || s.WinRateCIHigh > 1 || s.WinRateCILow < 0 {
				t.Fatalf("Wilson CI: %+v", s)
			}
			if s.DistinctVoters != 3 {
				t.Fatalf("each system was judged by 3 distinct verified people: %+v", s)
			}
		}
	}
	_, en, _ := board("?tier=public-passkey&lang=en")
	_, pt, _ := board("?lang=pt")
	_, every, _ := board("?lang=all")
	if en.BallotCount != 6 || en.Lang != "en" || len(en.Systems) != 2 || pt.BallotCount != 3 || len(pt.Systems) != 2 || every.BallotCount != 9 || every.Lang != "all" {
		t.Fatalf("lang filter: en %+v pt %+v all %+v", en, pt, every)
	}
	for _, q := range []string{"?tier=anchored", "?tier=everyone", "?vote_tier=nope", "?lang=..%2Fx"} {
		if code, _, body := board(q); code != 400 {
			t.Fatalf("%s: want 400, got %d %s", q, code, body)
		}
		if code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/receipt"+q, nil); code != 400 {
			t.Fatalf("receipt %s: want 400, got %d %s", q, code, body)
		}
	}

	code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/receipt?tier=public-passkey", nil)
	if code != 200 {
		t.Fatalf("receipt: %d %s", code, body)
	}
	var rec struct {
		SchemaVersion       string          `json:"schema_version"`
		ArenaID             string          `json:"arena_id"`
		VoteTier            string          `json:"vote_tier"`
		Lang                string          `json:"lang"`
		GeneratedAt         string          `json:"generated_at"`
		BallotCount         int             `json:"ballot_count"`
		DistinctVotersTotal int             `json:"distinct_voters_total"`
		Receipt             json.RawMessage `json:"receipt"`
		ReceiptSHA256       string          `json:"receipt_sha256"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(rec.Receipt)
	if rec.SchemaVersion != "arena-receipt.v1" || rec.ArenaID != "natural-voice" || rec.VoteTier != "public-passkey" || rec.Lang != "all" ||
		rec.GeneratedAt == "" || rec.BallotCount != 9 || rec.DistinctVotersTotal != 3 || rec.ReceiptSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("receipt: %s", body)
	}

	_, _, lbAll := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/leaderboard?tier=all", nil)
	_, _, rcAll := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/receipt?tier=all", nil)
	for where, out := range map[string][]byte{"leaderboard": lbAll, "receipt": body, "receipt all": rcAll} {
		assertNoPII(t, where, out)
		for _, sub := range subs {
			for _, id := range []string{"natural-voice", "visual-realism"} {
				if bytes.Contains(out, []byte(voterHash(id, sub))) {
					t.Fatalf("%s leaks a voter hash", where)
				}
			}
			if bytes.Contains(out, []byte(sub)) {
				t.Fatalf("%s leaks a subject", where)
			}
		}
		if bytes.Contains(out, []byte("client-anon")) || bytes.Contains(out, []byte(`"voter"`)) {
			t.Fatalf("%s leaks voter strings: %s", where, out)
		}
	}

	// Ledger read errors are 500s that never name a filesystem path.
	ledger := filepath.Join(st.Root, "arenas", "natural-voice", "votes.jsonl")
	if err := os.Rename(ledger, ledger+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ledger, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"leaderboard", "receipt", "pair"} {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/natural-voice/"+path, nil)
		if code != 500 || strings.Contains(string(body), st.Root) || strings.Contains(string(body), "votes.jsonl") {
			t.Fatalf("%s with an unreadable ledger: want 500 without a path, got %d %s", path, code, body)
		}
	}
	if code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas", nil); code != 500 || strings.Contains(string(body), st.Root) {
		t.Fatalf("list with an unreadable ledger: %d %s", code, body)
	}
}

func TestManifestLeaderboardDefaultTierWithoutVerifier(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	code, _, body := call(t, "GET", ts.URL+"/api/v1/arenas/plain-clarity/leaderboard", nil)
	if code != 200 || decode[maBoard](t, body).VoteTier != "all" {
		t.Fatalf("default tier without a verifier is all: %d %s", code, body)
	}
}

func TestManifestArenaCORS(t *testing.T) {
	_, ts := arenaServer(t, server.Options{})
	pairURL := ts.URL + "/api/v1/arenas/plain-clarity/pair"
	voteURL := ts.URL + "/api/v1/arenas/plain-clarity/vote"

	_, h, _ := call(t, "GET", pairURL, nil, origin(trustedOrigin))
	if h.Get("Access-Control-Allow-Origin") != trustedOrigin || h.Get("Access-Control-Allow-Credentials") != "true" || !strings.Contains(strings.Join(h.Values("Vary"), ","), "Origin") {
		t.Fatalf("trusted origin: %v", h)
	}
	_, h, _ = call(t, "GET", pairURL, nil, origin("https://evil.example"))
	if h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("untrusted GET gets an anonymous wildcard only: %v", h)
	}
	_, h, _ = call(t, "POST", voteURL, map[string]any{"pair_id": "x", "outcome": "A"}, origin("https://evil.example"))
	if h.Get("Access-Control-Allow-Origin") != "" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("untrusted POST gets no CORS grant: %v", h)
	}
	code, h, _ := call(t, "OPTIONS", voteURL, nil, origin("https://evil.example"), rawHeader("Access-Control-Request-Method", "POST"))
	if code != 204 || h.Get("Access-Control-Allow-Origin") != "" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("untrusted preflight: %d %v", code, h)
	}
	code, h, _ = call(t, "OPTIONS", voteURL, nil, origin(trustedOrigin), rawHeader("Access-Control-Request-Method", "POST"))
	if code != 204 || h.Get("Access-Control-Allow-Origin") != trustedOrigin || h.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("trusted preflight: %d %v", code, h)
	}
}
