package arena

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// --- fixtures ---

func writeFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeManifest(t *testing.T, root, dir string, m any) {
	t.Helper()
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "arenas", dir, ManifestFile), raw)
}

func cand(sys, model string, extra map[string]any) map[string]any {
	c := map[string]any{"system_key": sys, "model": model, "recipe_id": "recipe-" + sys}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

// voiceManifest is the Unfold Bench voice contract: two EN items and one PT-BR item.
func voiceManifest(t *testing.T, root string) map[string]any {
	t.Helper()
	dir := filepath.Join(root, "arenas", "natural-voice")
	items := []map[string]any{}
	for _, it := range []struct {
		id, lang string
		systems  []string
	}{
		{"en-gate-01", "en", []string{"sys-alpha", "sys-beta"}},
		{"en-gate-02", "en", []string{"sys-alpha", "sys-beta"}},
		{"pt-gate-01", "pt-BR", []string{"sys-alpha", "sys-gamma"}},
	} {
		var cands []map[string]any
		for i, sys := range it.systems {
			clip := "clips/" + it.id + "__c" + string(rune('1'+i)) + ".opus"
			writeFile(t, filepath.Join(dir, clip), []byte("OggS-"+it.id+"-"+sys))
			cands = append(cands, cand(sys, "Model/"+sys, map[string]any{"audio_file": clip, "transcript": "hi", "duration_ms": 4200}))
		}
		items = append(items, map[string]any{
			"item_id": it.id, "lang": it.lang, "prompt_text": "how long should i boil an egg",
			"context_label": "Voice reply · Neutral helpful tone", "candidates": cands,
		})
	}
	return map[string]any{
		"schema_version": SchemaVoice, "arena_id": "natural-voice",
		"title": "Natural Human Voice (EN + PT-BR)", "items": items,
	}
}

func textManifest() map[string]any {
	return map[string]any{
		"schema_version": SchemaGeneric, "arena_id": "plain-clarity", "title": "Plain Clarity", "modality": ModalityText,
		"items": []map[string]any{{
			"item_id": "tax-01", "lang": "en", "prompt_text": "explain a tax bracket",
			"candidates": []map[string]any{
				cand("sys-one", "Model/one", map[string]any{"response_text": "A bracket is..."}),
				cand("sys-two", "Model/two", map[string]any{"response_text": "Think of it as..."}),
			},
		}},
	}
}

func webManifest(t *testing.T, root string) map[string]any {
	dir := filepath.Join(root, "arenas", "live-app-craft")
	writeFile(t, filepath.Join(dir, "apps", "a.html"), []byte("<!doctype html><p>a</p>"))
	writeFile(t, filepath.Join(dir, "apps", "b.html"), []byte("<!doctype html><p>b</p>"))
	return map[string]any{
		"schema_version": SchemaGeneric, "arena_id": "live-app-craft", "title": "Live App Craft", "modality": ModalityWeb,
		"items": []map[string]any{{
			"item_id": "todo-app", "lang": "en", "prompt_text": "build a todo app",
			"candidates": []map[string]any{
				cand("web-a", "Model/a", map[string]any{"asset_file": "apps/a.html"}),
				cand("web-b", "Model/b", map[string]any{"asset_file": "apps/b.html"}),
			},
		}},
	}
}

func newVoiceEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	writeManifest(t, root, "natural-voice", voiceManifest(t, root))
	e, errs, err := NewEngine(root)
	if err != nil || len(errs) != 0 {
		t.Fatalf("engine: %v %v", err, errs)
	}
	return e, root
}

// --- manifests ---

func TestLoadValidManifests(t *testing.T) {
	root := t.TempDir()
	writeManifest(t, root, "natural-voice", voiceManifest(t, root))
	writeManifest(t, root, "plain-clarity", textManifest())
	writeManifest(t, root, "live-app-craft", webManifest(t, root))

	arenas, errs, err := LoadAll(root)
	if err != nil || len(errs) != 0 || len(arenas) != 3 {
		t.Fatalf("LoadAll: %v %v %d", err, errs, len(arenas))
	}
	byID := map[string]*Arena{}
	for _, a := range arenas {
		byID[a.ArenaID] = a
	}
	v := byID["natural-voice"]
	if v == nil || v.Modality != ModalityAudio || !v.AssetBacked() {
		t.Fatalf("voice manifest must default to audio_ab: %+v", v)
	}
	if got := strings.Join(v.Langs(), ","); got != "en,pt-br" {
		t.Fatalf("langs lowercased and sorted, got %q", got)
	}
	if got := strings.Join(v.Systems(), ","); got != "sys-alpha,sys-beta,sys-gamma" {
		t.Fatalf("systems %q", got)
	}
	if si, ok := v.System("sys-beta"); !ok || si.Model != "Model/sys-beta" {
		t.Fatalf("system info %+v", si)
	}
	if p := byID["plain-clarity"]; p == nil || p.Modality != ModalityText || p.AssetBacked() {
		t.Fatalf("plain-clarity: %+v", p)
	}
	if w := byID["live-app-craft"]; w == nil || w.Modality != ModalityWeb || !w.AssetBacked() {
		t.Fatalf("live-app-craft: %+v", w)
	}
}

func TestLoadAllSkipsDotsSymlinksAndReportsInvalid(t *testing.T) {
	root := t.TempDir()
	if arenas, errs, err := LoadAll(root); err != nil || len(arenas) != 0 || len(errs) != 0 {
		t.Fatalf("absent arenas dir must be no arenas: %v %v %v", arenas, errs, err)
	}
	writeManifest(t, root, "plain-clarity", textManifest())
	writeManifest(t, root, ".hidden", textManifest())
	outside := t.TempDir()
	m := textManifest()
	m["arena_id"] = "linked"
	writeManifest(t, outside, "linked", m)
	if err := os.Symlink(filepath.Join(outside, "arenas", "linked"), filepath.Join(root, "arenas", "linked")); err != nil {
		t.Fatal(err)
	}
	bad := textManifest()
	bad["arena_id"] = "other-name"
	writeManifest(t, root, "mismatch", bad)

	arenas, errs, err := LoadAll(root)
	if err != nil || len(arenas) != 1 || arenas[0].ArenaID != "plain-clarity" {
		t.Fatalf("want only plain-clarity, got %v %v", arenas, err)
	}
	if _, ok := errs["mismatch"]; !ok || len(errs) != 1 {
		t.Fatalf("mismatched arena must be reported, symlinks and dot dirs skipped silently: %v", errs)
	}
}

func TestInvalidArenaIDs(t *testing.T) {
	for _, id := range []string{"", "Natural-Voice", "-voice", "voice_arena", "voice/arena", "visual-realism", strings.Repeat("a", 65), "voice arena"} {
		m := Manifest{SchemaVersion: SchemaGeneric, ArenaID: id, Modality: ModalityText, Items: []Item{{
			ItemID: "x", Lang: "en", Candidates: []Candidate{{SystemKey: "a", Model: "m", ResponseText: "r"}, {SystemKey: "b", Model: "m", ResponseText: "r"}},
		}}}
		if _, err := validate(m, id, func(string) error { return nil }); err == nil {
			t.Fatalf("arena_id %q must be rejected", id)
		}
	}
	root := t.TempDir()
	m := textManifest()
	writeManifest(t, root, "other-dir", m)
	if _, err := Load(root, "other-dir"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("arena_id must match its directory: %v", err)
	}
	if _, err := Load(root, "visual-realism"); err == nil {
		t.Fatal("visual-realism is reserved")
	}
}

func TestManifestValidationErrors(t *testing.T) {
	type mutate func(t *testing.T, root string, m map[string]any)
	setAudio := func(item, c int, rel string) mutate {
		return func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[item]["candidates"].([]map[string]any)[c]["audio_file"] = rel
		}
	}
	cases := map[string]mutate{
		"path traversal":   setAudio(0, 0, "../secret.opus"),
		"nested traversal": setAudio(0, 0, "clips/../../secret.opus"),
		"absolute path":    setAudio(0, 0, "/etc/secret.opus"),
		"backslash":        setAudio(0, 0, "clips\\x.opus"),
		"dot component":    setAudio(0, 0, "clips/./en-gate-01__c1.opus"),
		"hidden file":      setAudio(0, 0, "clips/.x.opus"),
		"missing file":     setAudio(0, 0, "clips/nope.opus"),
		"exe extension": func(t *testing.T, root string, m map[string]any) {
			writeFile(t, filepath.Join(root, "arenas", "natural-voice", "clips", "x.exe"), []byte("MZ"))
			setAudio(0, 0, "clips/x.exe")(t, root, m)
		},
		"svg extension": func(t *testing.T, root string, m map[string]any) {
			writeFile(t, filepath.Join(root, "arenas", "natural-voice", "clips", "x.svg"), []byte("<svg/>"))
			setAudio(0, 0, "clips/x.svg")(t, root, m)
		},
		"html in audio arena": func(t *testing.T, root string, m map[string]any) {
			writeFile(t, filepath.Join(root, "arenas", "natural-voice", "clips", "x.html"), []byte("<p>"))
			setAudio(0, 0, "clips/x.html")(t, root, m)
		},
		"symlinked file escape": func(t *testing.T, root string, m map[string]any) {
			secret := filepath.Join(t.TempDir(), "secret.opus")
			writeFile(t, secret, []byte("secret"))
			if err := os.Symlink(secret, filepath.Join(root, "arenas", "natural-voice", "clips", "evil.opus")); err != nil {
				t.Fatal(err)
			}
			setAudio(0, 0, "clips/evil.opus")(t, root, m)
		},
		"symlinked dir escape": func(t *testing.T, root string, m map[string]any) {
			out := t.TempDir()
			writeFile(t, filepath.Join(out, "x.opus"), []byte("secret"))
			if err := os.Symlink(out, filepath.Join(root, "arenas", "natural-voice", "linked")); err != nil {
				t.Fatal(err)
			}
			setAudio(0, 0, "linked/x.opus")(t, root, m)
		},
		"duplicate item_id": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[1]["item_id"] = "en-gate-01"
		},
		"duplicate system_key": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[0]["candidates"].([]map[string]any)[1]["system_key"] = "sys-alpha"
		},
		"empty system_key": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[0]["candidates"].([]map[string]any)[1]["system_key"] = ""
		},
		"missing model": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[0]["candidates"].([]map[string]any)[1]["model"] = ""
		},
		"missing audio_file": setAudio(0, 1, ""),
		"invalid item_id": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[0]["item_id"] = "../x"
		},
		"empty item_id": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[0]["item_id"] = ""
		},
		"wrong modality for voice schema": func(t *testing.T, root string, m map[string]any) { m["modality"] = ModalityText },
		"unknown schema":                  func(t *testing.T, root string, m map[string]any) { m["schema_version"] = "arena-manifest.v9" },
		"one system named two models": func(t *testing.T, root string, m map[string]any) {
			m["items"].([]map[string]any)[1]["candidates"].([]map[string]any)[0]["model"] = "Other/model"
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			m := voiceManifest(t, root)
			mut(t, root, m)
			writeManifest(t, root, "natural-voice", m)
			if _, err := Load(root, "natural-voice"); err == nil {
				t.Fatalf("%s must be rejected", name)
			}
		})
	}
	// Modality-required fields of the generic schema.
	root := t.TempDir()
	tm := textManifest()
	delete(tm["items"].([]map[string]any)[0]["candidates"].([]map[string]any)[0], "response_text")
	writeManifest(t, root, "plain-clarity", tm)
	if _, err := Load(root, "plain-clarity"); err == nil {
		t.Fatal("text_ab requires response_text")
	}
	wm := webManifest(t, root)
	writeFile(t, filepath.Join(root, "arenas", "live-app-craft", "apps", "c.opus"), []byte("x"))
	wm["items"].([]map[string]any)[0]["candidates"].([]map[string]any)[0]["asset_file"] = "apps/c.opus"
	writeManifest(t, root, "live-app-craft", wm)
	if _, err := Load(root, "live-app-craft"); err == nil {
		t.Fatal("sandboxed_web_ab allows only .html")
	}
}

// --- ledger ---

func TestLedgerReadsUnterminatedAndHugeLinesAndReportsErrors(t *testing.T) {
	e, root := newVoiceEngine(t)
	path := filepath.Join(root, "arenas", "natural-voice", LedgerFile)
	huge := VoteRecord{ID: "huge", ItemID: "en-gate-01", SystemA: "sys-alpha", SystemB: "sys-beta", Outcome: "A", Voter: strings.Repeat("v", 200<<10)}
	l1, _ := json.Marshal(huge)
	l2, _ := json.Marshal(VoteRecord{ID: "last", ItemID: "en-gate-01", SystemA: "sys-alpha", SystemB: "sys-beta", Outcome: "B", Voter: "x"})
	writeFile(t, path, append(append(append(l1, '\n'), "\n  \n{not json}\n"...), l2...)) // no trailing newline
	votes, err := e.Votes("natural-voice")
	if err != nil || len(votes) != 2 || votes[0].ID != "huge" || votes[1].ID != "last" {
		t.Fatalf("want huge + unterminated last line, got %d %v", len(votes), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Votes("natural-voice"); err == nil {
		t.Fatal("a ledger that cannot be read must be an error")
	}
	if _, err := e.Leaderboard("natural-voice", TierAll, ""); err == nil {
		t.Fatal("leaderboard must propagate ledger read errors")
	}
	if _, err := e.NextPair("natural-voice", PairRequest{}); err == nil {
		t.Fatal("pair scheduling must propagate ledger read errors")
	}
}

func TestLedgerAppendCreates0600AndRefusesSymlink(t *testing.T) {
	e, root := newVoiceEngine(t)
	p, err := e.NextPair("natural-voice", PairRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "A", Voter: "v1"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "arenas", "natural-voice", LedgerFile)
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("ledger must be created 0600: %v %v", fi.Mode(), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	writeFile(t, target, nil)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	p, _ = e.NextPair("natural-voice", PairRequest{})
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "A", Voter: "v1"}); err == nil {
		t.Fatal("a symlinked ledger must not be appended to")
	}
	if b, _ := os.ReadFile(target); len(b) != 0 {
		t.Fatalf("symlink target was written: %s", b)
	}
}

// --- pairing, tokens, voting ---

func TestPairIsBlindAndTokensAreRevocable(t *testing.T) {
	e, root := newVoiceEngine(t)
	p, err := e.NextPair("natural-voice", PairRequest{Lang: "EN"})
	if err != nil || !p.Available || len(p.PairID) != 32 || p.Lang != "en" {
		t.Fatalf("pair: %+v %v", p, err)
	}
	raw, _ := json.Marshal(p)
	for _, leak := range []string{"sys-", "Model/", "recipe-", ".opus", "clips/", "system_key", "audio_file", "model"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Fatalf("pair view leaks %q: %s", leak, raw)
		}
	}
	tokA := strings.TrimPrefix(p.SideA.AssetURL, AssetPathPrefix+"natural-voice/asset/")
	tokB := strings.TrimPrefix(p.SideB.AssetURL, AssetPathPrefix+"natural-voice/asset/")
	if len(tokA) != 32 || len(tokB) != 32 || tokA == tokB {
		t.Fatalf("tokens %q %q", tokA, tokB)
	}
	asset, err := e.OpenAsset("natural-voice", tokA)
	if err != nil || asset.ContentType != "audio/ogg" {
		t.Fatalf("open asset: %v", err)
	}
	got, _ := io.ReadAll(asset.File)
	asset.File.Close()
	if !bytes.HasPrefix(got, []byte("OggS-"+p.ItemID)) {
		t.Fatalf("asset bytes %q", got)
	}
	if _, err := e.OpenAsset("plain-clarity", tokA); !errors.Is(err, ErrAssetNotFound) {
		t.Fatal("token must be bound to its arena")
	}

	res, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "A", Voter: "v"})
	if err != nil || res.SideA.SystemKey == "" || res.SideA.Model == "" || res.SideB.RecipeID == "" {
		t.Fatalf("vote must reveal both sides: %+v %v", res, err)
	}
	for _, tok := range []string{tokA, tokB} {
		if _, err := e.OpenAsset("natural-voice", tok); !errors.Is(err, ErrAssetNotFound) {
			t.Fatal("tokens must be revoked once the pair is voted")
		}
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "B", Voter: "v"}); !errors.Is(err, ErrPairVoted) {
		t.Fatalf("replay must be ErrPairVoted, got %v", err)
	}

	// A leaf swapped for a symlink after load is refused at open time.
	p2, _ := e.NextPair("natural-voice", PairRequest{Lang: "pt"})
	clip := filepath.Join(root, "arenas", "natural-voice", "clips", "pt-gate-01__c1.opus")
	secret := filepath.Join(t.TempDir(), "secret")
	writeFile(t, secret, []byte("secret"))
	if err := os.Remove(clip); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, clip); err != nil {
		t.Fatal(err)
	}
	clip2 := filepath.Join(root, "arenas", "natural-voice", "clips", "pt-gate-01__c2.opus")
	if err := os.Remove(clip2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, clip2); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{p2.SideA.AssetURL, p2.SideB.AssetURL} {
		if _, err := e.OpenAsset("natural-voice", u[strings.LastIndex(u, "/")+1:]); !errors.Is(err, ErrAssetNotFound) {
			t.Fatal("a symlinked asset must never be opened")
		}
	}
}

func TestPairExpiryAndBoundedEviction(t *testing.T) {
	e, _ := newVoiceEngine(t)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	e.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	e.MaxOpenPairs = 3

	var pairs []PairView
	for i := 0; i < 5; i++ {
		p, err := e.NextPair("natural-voice", PairRequest{})
		if err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, p)
		advance(time.Second)
	}
	if n, toks := e.OpenPairs(); n != 3 || toks != 6 {
		t.Fatalf("want 3 open pairs and 6 tokens, got %d %d", n, toks)
	}
	tok := func(p PairView) string { return p.SideA.AssetURL[strings.LastIndex(p.SideA.AssetURL, "/")+1:] }
	if _, err := e.OpenAsset("natural-voice", tok(pairs[0])); !errors.Is(err, ErrAssetNotFound) {
		t.Fatal("an evicted pair's tokens must be revoked")
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: pairs[0].PairID, Outcome: "A"}); !errors.Is(err, ErrPairNotFound) {
		t.Fatal("an evicted pair cannot be voted")
	}
	a, err := e.OpenAsset("natural-voice", tok(pairs[4]))
	if err != nil {
		t.Fatalf("newest pair still open: %v", err)
	}
	a.File.Close()

	advance(DefaultPairTTL)
	if _, err := e.OpenAsset("natural-voice", tok(pairs[4])); !errors.Is(err, ErrAssetNotFound) {
		t.Fatal("an expired pair's tokens must be revoked")
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: pairs[3].PairID, Outcome: "A"}); !errors.Is(err, ErrPairNotFound) {
		t.Fatal("an expired pair cannot be voted")
	}
}

func TestLeastVotedSchedulingAndVoterDedup(t *testing.T) {
	e, _ := newVoiceEngine(t)
	// The PT filter has exactly one matchup.
	p, err := e.NextPair("natural-voice", PairRequest{Lang: "pt", Voter: "client-1"})
	if err != nil || p.TotalPairs != 1 || p.ItemID != "pt-gate-01" {
		t.Fatalf("pt pair: %+v %v", p, err)
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "tie", Voter: "client-1"}); err != nil {
		t.Fatal(err)
	}
	done, _ := e.NextPair("natural-voice", PairRequest{Lang: "pt", Voter: "client-1"})
	if done.Available || !done.AllDone || done.JudgedByVoter != 1 || done.Remaining != 0 {
		t.Fatalf("voter has judged every pt matchup: %+v", done)
	}
	// The same string as a verified hash is a different voter.
	if p, _ := e.NextPair("natural-voice", PairRequest{Lang: "pt", Voter: "client-1", Verified: true}); !p.Available {
		t.Fatal("verified and unverified histories are separate")
	}
	// Least voted first: with en-gate-01 voted once, the next en pair is en-gate-02.
	p, _ = e.NextPair("natural-voice", PairRequest{Lang: "en"})
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "A", Voter: "x"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		q, _ := e.NextPair("natural-voice", PairRequest{Lang: "en"})
		if q.ItemID == p.ItemID {
			t.Fatalf("least-voted matchup must come first: got %s again", q.ItemID)
		}
	}
	if _, err := e.NextPair("natural-voice", PairRequest{Lang: "../x"}); !errors.Is(err, ErrInvalidLang) {
		t.Fatal("invalid lang must be refused")
	}
}

func TestVerifiedOneVotePerMatchupUnderRace(t *testing.T) {
	e, _ := newVoiceEngine(t)
	const n = 12
	ids := make([]string, n)
	for i := range ids {
		p, err := e.NextPair("natural-voice", PairRequest{Lang: "pt"})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = p.PairID
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.Vote("natural-voice", VoteRequest{PairID: ids[i], Outcome: "A", Voter: "hash-1", Verified: true})
		}(i)
	}
	wg.Wait()
	ok, dup := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrDuplicateVote):
			dup++
		default:
			t.Fatalf("unexpected %v", err)
		}
	}
	if ok != 1 || dup != n-1 {
		t.Fatalf("want 1 success and %d duplicates, got %d and %d", n-1, ok, dup)
	}
}

// --- leaderboard and receipt ---

func appendVotes(t *testing.T, e *Engine, recs ...VoteRecord) {
	t.Helper()
	a, _ := e.Arena("natural-voice")
	for i, r := range recs {
		if r.ID == "" {
			r.ID = randomHex(8)
		}
		r.ArenaID = "natural-voice"
		r.CreatedAt = time.Unix(int64(1_800_000_000+i), 0).UTC()
		if err := a.ledger.append(r); err != nil {
			t.Fatal(err)
		}
	}
}

func vrec(item, a, b, outcome, voter string, verified bool) VoteRecord {
	tier := runstore.VoterTierUnverified
	if verified {
		tier = runstore.VoterTierPublicPasskey
	}
	return VoteRecord{ItemID: item, SystemA: a, SystemB: b, Outcome: outcome, Voter: voter, VoterTier: tier}
}

func TestLeaderboardBradleyTerryWilsonTiersAndLang(t *testing.T) {
	e, _ := newVoiceEngine(t)
	var recs []VoteRecord
	// alpha beats beta 6-2 with a tie on EN (verified, distinct people), plus PT alpha vs gamma.
	for i, out := range []string{"A", "A", "A", "B", "A", "tie", "A", "B", "A"} {
		item := "en-gate-01"
		if i%2 == 1 {
			item = "en-gate-02"
		}
		recs = append(recs, vrec(item, "sys-alpha", "sys-beta", out, "hash-"+string(rune('a'+i)), true))
	}
	recs = append(recs,
		vrec("pt-gate-01", "sys-gamma", "sys-alpha", "A", "hash-a", true),
		vrec("pt-gate-01", "sys-gamma", "sys-alpha", "B", "hash-b", true),
		// A verified duplicate on one matchup counts once.
		vrec("pt-gate-01", "sys-alpha", "sys-gamma", "B", "hash-b", true),
		// Unverified votes only count in the all tier.
		vrec("en-gate-01", "sys-beta", "sys-alpha", "A", "client-x", false),
		vrec("en-gate-01", "sys-beta", "sys-alpha", "A", "client-x", false),
	)
	appendVotes(t, e, recs...)

	pub, err := e.Leaderboard("natural-voice", TierPublicPasskey, "")
	if err != nil {
		t.Fatal(err)
	}
	if pub.Method != MethodBradleyTerry || pub.Anchor != "sys-alpha" || pub.BallotCount != 11 || pub.VerifiedVotes != 12 || pub.UnverifiedVotes != 2 {
		t.Fatalf("public cut: %+v", pub)
	}
	if pub.DistinctVoters != 9 {
		t.Fatalf("distinct verified people: want 9, got %d", pub.DistinctVoters)
	}
	rows := map[string]Standing{}
	for _, s := range pub.Systems {
		rows[s.SystemKey] = s
	}
	alpha, beta := rows["sys-alpha"], rows["sys-beta"]
	if alpha.RatingMethod != MethodBradleyTerry || alpha.Rating == nil || *alpha.Rating != 1000 || beta.Rating == nil || *beta.Rating >= 1000 {
		t.Fatalf("alpha anchored at 1000 above beta: %+v %+v", alpha, beta)
	}
	if beta.RatingCILow == nil || !(*beta.RatingCILow < *beta.Rating && *beta.Rating < *beta.RatingCIHigh) {
		t.Fatalf("beta CI must bracket its rating: %+v", beta)
	}
	if alpha.Wins != 7 || alpha.Losses != 3 || alpha.Ties != 1 || alpha.Votes != 11 {
		t.Fatalf("alpha tally %+v", alpha)
	}
	if p, lo, hi := Wilson95(7, 11); alpha.WinRate != p || alpha.WinRateCILow != lo || alpha.WinRateCIHigh != hi || !(lo < p && p < hi) {
		t.Fatalf("alpha Wilson CI %+v", alpha)
	}
	if alpha.DistinctVoters != 9 || rows["sys-gamma"].DistinctVoters != 2 {
		t.Fatalf("distinct voters per system: %+v %+v", alpha, rows["sys-gamma"])
	}
	if pub.Systems[0].Rank != 1 {
		t.Fatalf("rank: %+v", pub.Systems)
	}

	all, err := e.Leaderboard("natural-voice", TierAll, "")
	if err != nil || all.BallotCount != 13 || all.VoteTier != TierAll {
		t.Fatalf("all cut: %+v %v", all, err)
	}
	for _, s := range all.Systems {
		if s.SystemKey == "sys-beta" && s.Wins != 4 {
			t.Fatalf("all tier must count unverified beta wins: %+v", s)
		}
	}

	en, _ := e.Leaderboard("natural-voice", TierPublicPasskey, "en")
	pt, _ := e.Leaderboard("natural-voice", TierPublicPasskey, "pt")
	if en.BallotCount != 9 || len(en.Systems) != 2 || pt.BallotCount != 2 || len(pt.Systems) != 2 || pt.Lang != "pt" || en.Lang != "en" {
		t.Fatalf("lang filter: en %d/%d pt %d/%d", en.BallotCount, len(en.Systems), pt.BallotCount, len(pt.Systems))
	}
	if _, err := e.Leaderboard("natural-voice", "everyone", ""); !errors.Is(err, ErrInvalidTier) {
		t.Fatal("invalid tier")
	}

	rec, err := e.Receipt("natural-voice", TierPublicPasskey, "")
	if err != nil || rec.SchemaVersion != "arena-receipt.v1" || rec.BallotCount != 11 || rec.DistinctVotersTotal != 9 {
		t.Fatalf("receipt: %+v %v", rec, err)
	}
	sum, _ := ReceiptSHA256(rec.Receipt)
	if rec.ReceiptSHA256 != sum || len(sum) != 64 {
		t.Fatal("receipt hash mismatch")
	}
	raw, _ := json.Marshal(rec)
	for _, leak := range []string{"hash-", "client-x", "u:"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Fatalf("receipt leaks %q: %s", leak, raw)
		}
	}
	again, _ := e.Receipt("natural-voice", TierPublicPasskey, "")
	if again.ReceiptSHA256 != rec.ReceiptSHA256 {
		t.Fatal("receipt hash must be deterministic")
	}
}

func TestLeaderboardEloFallbackWhenSeparated(t *testing.T) {
	e, _ := newVoiceEngine(t)
	appendVotes(t, e,
		vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "h1", true),
		vrec("en-gate-02", "sys-beta", "sys-alpha", "B", "h2", true),
	)
	lb, err := e.Leaderboard("natural-voice", TierPublicPasskey, "en")
	if err != nil || lb.Method != MethodElo || lb.Pending == "" {
		t.Fatalf("separated outcomes must fall back to Elo: %+v %v", lb, err)
	}
	if lb.Systems[0].SystemKey != "sys-alpha" || lb.Systems[0].RatingMethod != MethodElo || *lb.Systems[0].Rating <= 1000 {
		t.Fatalf("elo order: %+v", lb.Systems)
	}
	empty, _ := e.Leaderboard("natural-voice", TierPublicPasskey, "pt")
	if empty.Method != MethodNone || empty.Systems[0].Rating != nil || empty.Systems[0].RatingMethod != MethodUnrated {
		t.Fatalf("no votes: %+v", empty)
	}
	if r, err := e.Receipt("natural-voice", TierPublicPasskey, "pt"); err != nil || r.Receipt.Pairs == nil || len(r.Receipt.Pairs) != 0 {
		t.Fatalf("empty receipt: %+v %v", r, err)
	}
}

func TestLeaderboardToleratesRepeatedUnverifiedVotesWithoutIDs(t *testing.T) {
	e, root := newVoiceEngine(t)
	line := `{"item_id":"en-gate-01","system_a":"sys-alpha","system_b":"sys-beta","outcome":"A","voter":"same","voter_tier":"unverified"}` + "\n"
	writeFile(t, filepath.Join(root, "arenas", "natural-voice", LedgerFile), []byte(line+line+line))
	lb, err := e.Leaderboard("natural-voice", TierAll, "")
	if err != nil || lb.BallotCount != 3 || lb.DistinctVoters != 1 {
		t.Fatalf("repeated unverified votes: %+v %v", lb, err)
	}
}

// --- Astra review fixes (1ff3682c) ---

func TestLedgerAppendRestoresBoundaryAfterUnterminatedRecord(t *testing.T) {
	e, root := newVoiceEngine(t)
	path := filepath.Join(root, "arenas", "natural-voice", LedgerFile)
	first, _ := json.Marshal(vrec("pt-gate-01", "sys-alpha", "sys-gamma", "A", "hash-1", true))
	writeFile(t, path, first) // valid ballot, no trailing newline
	if lb, err := e.Leaderboard("natural-voice", TierPublicPasskey, ""); err != nil || lb.BallotCount != 1 {
		t.Fatalf("seeded ballot must count: %+v %v", lb, err)
	}
	p, err := e.NextPair("natural-voice", PairRequest{Lang: "pt", Voter: "hash-2", Verified: true})
	if err != nil || !p.Available {
		t.Fatalf("pair: %+v %v", p, err)
	}
	if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "B", Voter: "hash-2", Verified: true}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); len(lines) != 2 || !strings.HasSuffix(string(b), "\n") {
		t.Fatalf("want two newline-terminated records, got %q", b)
	}
	if lb, err := e.Leaderboard("natural-voice", TierPublicPasskey, ""); err != nil || lb.BallotCount != 2 || lb.DistinctVoters != 2 {
		t.Fatalf("both ballots must count: %+v %v", lb, err)
	}
	// Both ballots stay visible to the verified duplicate check.
	for _, voter := range []string{"hash-1", "hash-2"} {
		p, err := e.NextPair("natural-voice", PairRequest{Lang: "pt"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Vote("natural-voice", VoteRequest{PairID: p.PairID, Outcome: "A", Voter: voter, Verified: true}); !errors.Is(err, ErrDuplicateVote) {
			t.Fatalf("%s: want duplicate, got %v", voter, err)
		}
	}
	// A terminated ledger gets no extra blank line.
	before, _ := os.ReadFile(path)
	appendVotes(t, e, vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "u", false))
	after, _ := os.ReadFile(path)
	if !bytes.HasPrefix(after, before) || bytes.Contains(after[len(before):], []byte("\n\n")) || after[len(before)] == '\n' {
		t.Fatalf("append to a terminated ledger must not add a blank line: %q", after[len(before):])
	}
}

func TestLedgerRefusesFIFOAndSymlinkedArenaDirectory(t *testing.T) {
	e, root := newVoiceEngine(t)
	arenaDir := filepath.Join(root, "arenas", "natural-voice")
	path := filepath.Join(arenaDir, LedgerFile)
	if err := mkfifo(path); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 3)
	go func() {
		_, err := e.Votes("natural-voice")
		done <- err
		a, _ := e.Arena("natural-voice")
		done <- a.ledger.append(vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "u", false))
		_, err = e.Leaderboard("natural-voice", TierAll, "")
		done <- err
	}()
	for i := 0; i < 3; i++ {
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("step %d: a FIFO ledger must be refused", i)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "a FIFO ledger must not block")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	// Swap the arena directory for a symlink to a look-alike outside the arena tree.
	elsewhere := t.TempDir()
	moved := filepath.Join(elsewhere, "natural-voice")
	if err := os.Rename(arenaDir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, arenaDir); err != nil {
		t.Fatal(err)
	}
	a, _ := e.Arena("natural-voice")
	if err := a.ledger.append(vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "u", false)); err == nil {
		t.Fatal("a symlinked arena directory must not be appended through")
	}
	if _, err := os.Lstat(filepath.Join(moved, LedgerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nothing may be written outside the arena: %v", err)
	}
	if _, err := e.Votes("natural-voice"); err == nil {
		t.Fatal("a symlinked arena directory must not be read through")
	}
	if _, err := openArenaFile(root, "natural-voice", "clips/en-gate-01__c1.opus"); err == nil {
		t.Fatal("an asset under a symlinked arena directory must be refused")
	}
}

func TestPerSystemDistinctVotersCountPeopleNotBallots(t *testing.T) {
	e, _ := newVoiceEngine(t)
	appendVotes(t, e,
		vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "solo", false),
		vrec("en-gate-01", "sys-beta", "sys-alpha", "B", "solo", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "tie", "solo", false),
	)
	lb, err := e.Leaderboard("natural-voice", TierAll, "en")
	if err != nil || lb.BallotCount != 3 || lb.DistinctVoters != 1 {
		t.Fatalf("all cut: %+v %v", lb, err)
	}
	for _, s := range lb.Systems {
		if s.Votes != 3 || s.DistinctVoters != 1 {
			t.Fatalf("row %s: want 3 votes from 1 voter, got %+v", s.SystemKey, s)
		}
	}
	rec, err := e.Receipt("natural-voice", TierAll, "en")
	if err != nil || rec.BallotCount != 3 || rec.DistinctVotersTotal != 1 {
		t.Fatalf("receipt: %+v %v", rec, err)
	}
	if len(rec.Receipt.DistinctVoters) != 2 || rec.Receipt.DistinctVoters["sys-alpha"] != 1 || rec.Receipt.DistinctVoters["sys-beta"] != 1 {
		t.Fatalf("receipt per-system distinct voters: %+v", rec.Receipt.DistinctVoters)
	}
	raw, _ := json.Marshal(rec.Receipt)
	sum := sha256.Sum256(raw)
	if rec.ReceiptSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("receipt_sha256 must hash the emitted receipt")
	}
	var total int
	for _, p := range rec.Receipt.Pairs {
		total += p.Tally.Total()
	}
	if total != 3 {
		t.Fatalf("every ballot must enter the tally, got %d", total)
	}
}

func TestVoterStringsWithBallotSuffixesNeverCollide(t *testing.T) {
	e, _ := newVoiceEngine(t)
	appendVotes(t, e,
		vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "x", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "x", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "B", "x#1", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "B", "x#0", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "tie", "ballot:1", false),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "tie", "ballot:1", true),
		vrec("en-gate-01", "sys-alpha", "sys-beta", "A", "verified:x", false),
	)
	lb, err := e.Leaderboard("natural-voice", TierAll, "en")
	if err != nil || lb.BallotCount != 7 || lb.DistinctVoters != 6 {
		t.Fatalf("want 7 ballots from 6 voters, got %+v %v", lb, err)
	}
	for _, s := range lb.Systems {
		if s.Votes != 7 || s.DistinctVoters != 6 {
			t.Fatalf("row %+v", s)
		}
	}
}

// --- Astra re-review fixes (77c457d1) ---

// withinDeadline runs fn and fails the test if it does not return within a short timeout.
func withinDeadline(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "%s: blocked on a FIFO", what)
		return nil
	}
}

func TestFIFOInDirectoryPositionFailsWithoutBlocking(t *testing.T) {
	for _, step := range []string{"arena", "clips"} {
		t.Run(step, func(t *testing.T) {
			e, root := newVoiceEngine(t)
			p, err := e.NextPair("natural-voice", PairRequest{Lang: "pt"})
			if err != nil || !p.Available {
				t.Fatalf("pair: %+v %v", p, err)
			}
			arenaDir := filepath.Join(root, "arenas", "natural-voice")
			dir := arenaDir
			if step == "clips" {
				dir = filepath.Join(arenaDir, "clips")
			}
			if err := os.Rename(dir, filepath.Join(t.TempDir(), "moved")); err != nil {
				t.Fatal(err)
			}
			if err := mkfifo(dir); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
			a, _ := e.Arena("natural-voice")
			checks := map[string]func() error{
				"openArenaLeaf asset": func() error {
					f, err := openArenaLeaf(root, "natural-voice", "clips/pt-gate-01__c1.opus", os.O_RDONLY, 0)
					if f != nil {
						f.Close()
					}
					return err
				},
				"OpenAsset": func() error {
					u := p.SideA.AssetURL
					as, err := e.OpenAsset("natural-voice", u[strings.LastIndex(u, "/")+1:])
					if as != nil {
						as.File.Close()
					}
					return err
				},
			}
			if step == "arena" {
				checks["ledger read"] = func() error { _, err := e.Votes("natural-voice"); return err }
				checks["ledger append"] = func() error {
					return a.ledger.append(vrec("pt-gate-01", "sys-alpha", "sys-gamma", "A", "u", false))
				}
				checks["leaderboard"] = func() error { _, err := e.Leaderboard("natural-voice", TierAll, ""); return err }
			}
			for name, fn := range checks {
				if err := withinDeadline(t, name, fn); err == nil {
					t.Fatalf("%s: a FIFO directory step must be refused", name)
				}
			}
			if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("the FIFO must stay untouched: %v %v", fi, err)
			}
		})
	}
}

func TestDanglingLedgerSymlinkIsAnErrorNotAnEmptyLedger(t *testing.T) {
	e, root := newVoiceEngine(t)
	arenaDir := filepath.Join(root, "arenas", "natural-voice")
	if err := os.Symlink("missing-target", filepath.Join(arenaDir, LedgerFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	votes, err := e.Votes("natural-voice")
	if err == nil {
		t.Fatalf("a dangling ledger symlink must be an error, got %d votes and nil", len(votes))
	}
	requireSymlinkLoopErr(t, "reading through a dangling ledger symlink", err)
	if _, err := e.Leaderboard("natural-voice", TierAll, ""); err == nil {
		t.Fatal("leaderboard must fail on a dangling ledger symlink")
	}
	if _, err := e.Receipt("natural-voice", TierAll, ""); err == nil {
		t.Fatal("receipt must fail on a dangling ledger symlink")
	}
	a, _ := e.Arena("natural-voice")
	err = a.ledger.append(vrec("pt-gate-01", "sys-alpha", "sys-gamma", "A", "u", false))
	if err == nil {
		t.Fatal("append through a dangling ledger symlink must fail")
	}
	requireSymlinkLoopErr(t, "append through a dangling ledger symlink", err)
	if _, err := os.Lstat(filepath.Join(arenaDir, "missing-target")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("append must not create the symlink target: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(arenaDir, LedgerFile)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the ledger symlink must stay untouched: %v %v", fi, err)
	}
}
