package server_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

var roundModels = []string{
	"gpt-6.3-astra", "gemini-4-neon", "gemini-4-hydrogen", "claude-opus-5-5", "thinkingmachines/Inkling-2-Mini",
	"Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-35B-A3B-FP8", "nvidia/Qwen4-35B-A3B-NVFP4", "local/Swift-Qwen4-35B-A3B-FP8", "local/Qwen4-35B-A3B-Unbound",
}

type roundPair struct {
	PairID string `json:"pair_id"`
	Task   string `json:"task"`
	Light  bool   `json:"light"`
	SideA  struct {
		VideoURL string `json:"video_url"`
	} `json:"side_a"`
}

type roundResp struct {
	Kind  string      `json:"kind"`
	Day   string      `json:"day"`
	Done  int         `json:"done"`
	Pairs []roundPair `json:"pairs"`
}

type revealResp struct {
	VoteID  string         `json:"vote_id"`
	Outcome string         `json:"outcome"`
	Others  map[string]int `json:"others"`
	RevealA struct {
		Meta runstore.RunMeta `json:"meta"`
	} `json:"reveal_a"`
	RevealB struct {
		Meta runstore.RunMeta `json:"meta"`
	} `json:"reveal_b"`
}

func (r revealResp) films() string {
	ids := []string{r.RevealA.Meta.ID, r.RevealB.Meta.ID}
	slices.Sort(ids)
	return strings.Join(ids, " ")
}

func putFile(t testing.TB, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func roundServer(t *testing.T) (*runstore.Store, *httptest.Server) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, scene := range canonicalV2Scenes {
		for _, model := range roundModels {
			id := seedSuiteRun(t, st, scene, "2.0", model, nil, nil, runstore.EvalReport{Passed: true, VideoFile: "showcase.mp4", SegmentVideos: []string{"segments/seg_0.mp4"}})
			for _, name := range []string{"showcase.mp4", "segments/seg_0.mp4"} {
				putFile(t, filepath.Join(st.RunsDir(), id, name), []byte("film of "+id))
			}
		}
	}
	return st, serve(t, st)
}

// serve starts a server on a store that others may use as well.
func serve(t *testing.T, st *runstore.Store) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(server.New(server.Options{Store: st, ValidRunsOnly: true, AllowSubmit: true}).Handler())
	t.Cleanup(ts.Close)
	return ts
}

func appendTo(t *testing.T, name, text string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// touchRuns sends a change that fails, after which the server must look at the runs again.
func touchRuns(t *testing.T, ts *httptest.Server) {
	t.Helper()
	if code, _, _ := call(t, "PATCH", ts.URL+"/api/v1/submissions/r-wet-lot/none/recipe", map[string]string{"id": "x"}); code < 400 {
		t.Fatal(code)
	}
}

func getRound(t *testing.T, ts *httptest.Server, query string) roundResp {
	t.Helper()
	code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/round?"+query, nil)
	if code != 200 {
		t.Fatalf("round %s: %d %s", query, code, body)
	}
	return decode[roundResp](t, body)
}

func castVote(t *testing.T, ts *httptest.Server, body map[string]any) revealResp {
	t.Helper()
	code, _, out := call(t, "POST", ts.URL+"/api/v1/arena/vote", body)
	if code != 200 {
		t.Fatalf("vote: %d %s", code, out)
	}
	return decode[revealResp](t, out)
}

// playRound votes on every pair of a round and returns the answers.
func playRound(t *testing.T, ts *httptest.Server, query, voter string) []revealResp {
	t.Helper()
	var out []revealResp
	for _, p := range getRound(t, ts, query+"&voter="+voter).Pairs {
		out = append(out, castVote(t, ts, map[string]any{"pair_id": p.PairID, "outcome": "A", "voter": voter}))
	}
	return out
}

func TestRoundSaysNothingAboutTheModels(t *testing.T) {
	_, ts := roundServer(t)
	for _, kind := range []string{"free", "daily", "versions"} {
		code, header, body := call(t, "GET", ts.URL+"/api/v1/arena/round?voter=v1&kind="+kind, nil)
		if code != 200 || header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %v", kind, code, header)
		}
		raw := decode[map[string]any](t, body)
		for _, key := range slices.Collect(maps.Keys(raw)) {
			if !slices.Contains([]string{"kind", "day", "done", "pairs"}, key) {
				t.Errorf("%s: unexpected field %q", kind, key)
			}
		}
		for _, p := range raw["pairs"].([]any) {
			pair := p.(map[string]any)
			id := pair["pair_id"].(string)
			want := map[string]any{
				"pair_id": id, "task": pair["task"], "light": false, // about both films, see the next test
				"side_a": map[string]any{"video_url": "/api/v1/arena/video/" + id + "/a?voter=v1"},
				"side_b": map[string]any{"video_url": "/api/v1/arena/video/" + id + "/b?voter=v1"},
			}
			if !reflect.DeepEqual(pair, want) {
				t.Fatalf("%s: a pair says more than it may: %v", kind, pair)
			}
			// Nothing but the length says anything about the film, and no copy may be kept: an answer
			// that a cache or a second visitor can compare would be proof of a name.
			for _, headers := range [][2]string{{"", ""}, {"Range", "bytes=0-3"}, {"If-None-Match", `"x"`}} {
				_, h, _ := call(t, "GET", ts.URL+"/api/v1/arena/video/"+id+"/a?voter=v1", nil, func(r *http.Request) {
					if headers[0] != "" {
						r.Header.Set(headers[0], headers[1])
					}
				})
				for _, own := range []string{"Date", "Content-Length", "Content-Range"} {
					h.Del(own)
				}
				if fmt.Sprint(h) != "map[Accept-Ranges:[bytes] Access-Control-Allow-Headers:[Content-Type] Access-Control-Allow-Methods:[GET, HEAD, OPTIONS] Access-Control-Allow-Origin:[*] Cache-Control:[no-store] Content-Type:[video/mp4] Vary:[Origin] X-Content-Type-Options:[nosniff]]" {
					t.Fatalf("a film header can tell the films apart: %v", h)
				}
			}
		}
	}
}

// Half of the films have a light clip. A pair shows two of them or none, says which, and its vote
// keeps that.
func TestRoundPairsAreLightOnBothSidesOrOnNone(t *testing.T) {
	st, ts := roundServer(t)
	runs, err := st.List("")
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range runs {
		if i%2 == 0 {
			continue
		}
		task, err := tasks.Load(b.Meta.Task)
		if err != nil {
			t.Fatal(err)
		}
		seconds, _ := task.ArenaSegmentSeconds("seg_0.mp4")
		putFile(t, filepath.Join(b.Dir, runstore.LightDir, "seg_0.mp4"), make([]byte, runstore.LightClipBytes(seconds)))
	}
	seen := map[bool]int{}
	for i := range 6 {
		for _, p := range getRound(t, ts, fmt.Sprintf("voter=v%d", i)).Pairs {
			for _, side := range []string{"a", "b"} {
				_, _, film := call(t, "GET", ts.URL+"/api/v1/arena/video/"+p.PairID+"/"+side+fmt.Sprintf("?voter=v%d", i), nil)
				if (len(film) > 1000) != p.Light {
					t.Fatalf("pair with light=%t shows %d bytes", p.Light, len(film))
				}
			}
			if seen[p.Light]++; seen[p.Light] == 1 {
				castVote(t, ts, map[string]any{"pair_id": p.PairID, "outcome": "A", "voter": fmt.Sprintf("v%d", i)})
				votes, err := st.ListVotes("")
				if err != nil {
					t.Fatal(err)
				}
				if got := votes[len(votes)-1].Light; got != p.Light {
					t.Errorf("vote on a pair with light=%t says %t", p.Light, got)
				}
			}
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Fatalf("both kinds of pairs are needed: %v", seen)
	}
}

func TestFreeRoundShowsDifferentModelsAndNoFilmTwice(t *testing.T) {
	_, ts := roundServer(t)
	bases := server.BaseModelsOf(roundModels)
	seen, scenes := map[string]bool{}, map[string]int{}
	appear := map[string]int{}
	reveals := playRound(t, ts, "kind=free", "v1")
	if len(reveals) != 10 {
		t.Fatalf("%d pairs, want 10", len(reveals))
	}
	for _, r := range reveals {
		a, b := bases[r.RevealA.Meta.Model], bases[r.RevealB.Meta.Model]
		if a == b {
			t.Errorf("%s against %s", r.RevealA.Meta.Model, r.RevealB.Meta.Model)
		}
		appear[a]++
		appear[b]++
		scenes[r.RevealA.Meta.Task]++
		for _, id := range []string{r.RevealA.Meta.ID, r.RevealB.Meta.ID} {
			if seen[id] {
				t.Errorf("film %s twice in one round", id)
			}
			seen[id] = true
		}
	}
	for _, scene := range canonicalV2Scenes {
		if scenes[scene] != 2 {
			t.Errorf("scene %s %d times, want 2", scene, scenes[scene])
		}
	}
	// Six models share twenty places. A round that asks what it does not know meets all of them.
	if len(appear) != 6 {
		t.Errorf("the first round met only %v", appear)
	}
	// The next round has films that this voter has not seen, as long as there are enough.
	again := 0
	for _, r := range playRound(t, ts, "kind=free", "v1") {
		for _, id := range []string{r.RevealA.Meta.ID, r.RevealB.Meta.ID} {
			if seen[id] {
				again++
			}
		}
	}
	if again > 14 { // 5 models with one film per scene, 25 films; 20 of the 50 films are used up
		t.Errorf("%d of 20 films came back in the second round", again)
	}
}

// The page asks nobody to have seen a model that no round can show.
func TestTheListSaysWhichFilmsTheFeedCanShow(t *testing.T) {
	st, ts := roundServer(t)
	for _, video := range []string{"", "lost.mp4"} {
		seedSuiteRun(t, st, "r-wet-lot", "2.0", "nofilm-"+video, nil, nil, runstore.EvalReport{Passed: true, VideoFile: video})
	}
	touchRuns(t, ts)
	films := func(query string) map[string]bool {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard?suite=2.0"+query, nil)
		if code != 200 {
			t.Fatal(code, string(body))
		}
		out := map[string]bool{}
		for _, r := range decode[struct {
			Rows []struct {
				Scenes []struct {
					RunID string `json:"run_id"`
					Film  bool   `json:"film"`
				} `json:"scene_scores"`
			} `json:"rows"`
		}](t, body).Rows {
			for _, s := range r.Scenes {
				if s.RunID != "" {
					out[s.RunID] = s.Film
				}
			}
		}
		return out
	}
	yes, no := 0, 0
	for id, film := range films("") {
		if film == strings.Contains(id, "nofilm") {
			t.Errorf("%s: film %v", id, film)
		}
		if film {
			yes++
		} else {
			no++
		}
	}
	if want := len(canonicalV2Scenes) * len(roundModels); yes != want || no != 2 {
		t.Errorf("%d films and %d runs without one, want %d and 2", yes, no, want)
	}
	for id, film := range films("&scoring=v2.2") {
		if film {
			t.Errorf("%s: v2.2 stays as it was published", id)
		}
	}
}

func TestVersionsAndCloseRounds(t *testing.T) {
	_, ts := roundServer(t)
	bases := server.BaseModelsOf(roundModels)
	reveals := playRound(t, ts, "kind=versions", "v1")
	if len(reveals) != 10 {
		t.Fatalf("%d pairs, want 10", len(reveals))
	}
	for _, r := range reveals {
		if bases[r.RevealA.Meta.Model] != bases[r.RevealB.Meta.Model] || r.RevealA.Meta.Model == r.RevealB.Meta.Model {
			t.Errorf("%s against %s", r.RevealA.Meta.Model, r.RevealB.Meta.Model)
		}
	}
	if n := len(getRound(t, ts, "kind=close").Pairs); n != 0 {
		t.Errorf("%d nearly equal pairs without any judge", n)
	}
	one := getRound(t, ts, "kind=free&task=last-call")
	if len(one.Pairs) < 3 || slices.ContainsFunc(one.Pairs, func(p roundPair) bool { return p.Task != "last-call" }) {
		t.Errorf("a round of one scene: %+v", one)
	}
	for _, query := range []string{"kind=best", "task=../runs"} {
		if code, _, _ := call(t, "GET", ts.URL+"/api/v1/arena/round?"+query, nil); code != 400 {
			t.Errorf("%s: %d, want 400", query, code)
		}
	}
}

func TestFeedVoteIsStoredOnceAndRepeatsItsAnswer(t *testing.T) {
	st, ts := roundServer(t)
	pair := getRound(t, ts, "kind=free&voter=v1").Pairs[0].PairID
	vote := map[string]any{"pair_id": pair, "outcome": "B", "voter": "v1", "vote_key": "k1", "layout": "stacked", "watch_ms": 2400}
	first := castVote(t, ts, vote)
	if second := castVote(t, ts, vote); !reflect.DeepEqual(first, second) {
		t.Errorf("the repeated answer differs: %+v and %+v", first, second)
	}
	for _, other := range []map[string]any{
		{"pair_id": pair, "outcome": "A", "voter": "v1", "vote_key": "k2"},
		{"pair_id": pair, "outcome": "B", "voter": "v1"},
	} {
		if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", other); code != 409 {
			t.Errorf("a second vote %v: %d, want 409", other, code)
		}
	}
	votes, err := st.ListVotes("")
	if err != nil || len(votes) != 1 {
		t.Fatalf("%d votes, %v", len(votes), err)
	}
	v := votes[0]
	if !strings.HasPrefix(v.Round, "free:") || v.Layout != "stacked" || v.WatchMs != 2400 || v.Outcome != "B" || v.Voter != "v1" {
		t.Errorf("stored %+v", v)
	}

	// Nothing but the known values reaches the file, and a vote from /compare gets no new field.
	castVote(t, ts, map[string]any{"pair_id": getRound(t, ts, "kind=free&voter=v2").Pairs[0].PairID, "outcome": "tie", "voter": "v2", "layout": "<b>", "watch_ms": -5})
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?suite=2.0&voter=v3", nil)
	castVote(t, ts, map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "A", "voter": "v3"})
	f, err := os.Open(st.VotesPath())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []map[string]any
	for sc := bufio.NewScanner(f); sc.Scan(); {
		lines = append(lines, decode[map[string]any](t, sc.Bytes()))
	}
	if len(lines) != 3 || lines[1]["layout"] != nil || lines[1]["watch_ms"] != nil {
		t.Fatalf("stored lines: %v", lines)
	}
	for _, key := range []string{"round", "pair", "key", "layout", "watch_ms"} {
		if _, ok := lines[2][key]; ok {
			t.Errorf("a vote from /compare has %q", key)
		}
	}
}

func TestDailyRoundIsTheSameForEverybody(t *testing.T) {
	_, ts := roundServer(t)
	server.RoundsAt(t, time.Date(2027, 3, 4, 23, 59, 0, 0, time.UTC))
	films := func(rs []revealResp) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.films())
		}
		slices.Sort(out)
		return out
	}
	first := playRound(t, ts, "kind=daily", "v1")
	if len(first) != 10 {
		t.Fatalf("%d pairs, want 10", len(first))
	}
	if second := playRound(t, ts, "kind=daily", "v2"); !slices.Equal(films(first), films(second)) {
		t.Error("two people got different daily rounds")
	}
	bases, count := server.BaseModelsOf(roundModels), map[string]int{}
	for _, r := range first {
		count[bases[r.RevealA.Meta.Model]]++
		count[bases[r.RevealB.Meta.Model]]++
	}
	for m, n := range count {
		if n > 4 {
			t.Errorf("%s plays %d times in one day", m, n)
		}
	}

	// Who stops in the middle goes on with the rest.
	pairs := getRound(t, ts, "kind=daily&voter=v3").Pairs
	for _, p := range pairs[:3] {
		castVote(t, ts, map[string]any{"pair_id": p.PairID, "outcome": "tie", "voter": "v3"})
	}
	if rest := getRound(t, ts, "kind=daily&voter=v3"); rest.Done != 3 || len(rest.Pairs) != 7 || rest.Day != "2027-03-04" {
		t.Errorf("after three answers: done %d, %d left, day %s", rest.Done, len(rest.Pairs), rest.Day)
	}
	if over := getRound(t, ts, "kind=daily&voter=v1"); over.Done != 10 || len(over.Pairs) != 0 {
		t.Errorf("a finished day: done %d, %d left", over.Done, len(over.Pairs))
	}

	server.RoundsAt(t, time.Date(2027, 3, 5, 0, 0, 0, 0, time.UTC))
	if next := playRound(t, ts, "kind=daily", "v1"); slices.Equal(films(first), films(next)) {
		t.Error("the next day has the same pairs")
	}
}

func TestDailyVotesNeverCountInARating(t *testing.T) {
	st, ts := roundServer(t)
	runs, err := st.List("r-wet-lot")
	if err != nil {
		t.Fatal(err)
	}
	var astra, neon runstore.RunMeta
	for _, b := range runs {
		switch b.Meta.Model {
		case "gpt-6.3-astra":
			astra = b.Meta
		case "gemini-4-neon":
			neon = b.Meta
		}
	}
	cast := func(n int, round string) {
		for i := range n {
			v := runstore.VoteRecord{ID: fmt.Sprintf("%s%d", round, i), SuiteVersion: "2.0", Task: "r-wet-lot", RunA: astra.ID, RunB: neon.ID, Outcome: "A", Voter: fmt.Sprintf("p%d", i), Round: round, CreatedAt: time.Now().UTC()}
			if i%2 == 1 { // whichever stood first
				v.RunA, v.RunB, v.Outcome = v.RunB, v.RunA, "B"
			}
			if err := st.AppendVote(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	counted := func() int {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard?suite=2.0", nil)
		for _, r := range decode[struct {
			Rows []struct {
				Model string `json:"model"`
				Votes int    `json:"votes"`
			} `json:"rows"`
		}](t, body).Rows {
			if r.Model == "gpt-6.3-astra" {
				return r.Votes
			}
		}
		return -1
	}
	cast(35, "daily:2027-03-04")
	if n := counted(); n > 0 {
		t.Errorf("35 daily votes count as %d", n)
	}
	cast(25, "free:x")
	cast(2, "close:x")
	cast(3, "")
	if n := counted(); n != 30 {
		t.Errorf("with 30 other votes the rating counts %d", n)
	}
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arenas", nil)
	if !strings.Contains(string(body), `"unverified_votes":30`) {
		t.Errorf("the list of arenas counts other votes than the rating: %s", body)
	}
}

// What a voter has judged does not come back in any round, also when it was another attempt of the
// same system: that vote would be refused.
func TestAJudgedMatchupDoesNotComeBack(t *testing.T) {
	st, ts := roundServer(t)
	runs, err := st.List("r-wet-lot")
	if err != nil {
		t.Fatal(err)
	}
	name := func(a, b runstore.RunMeta) string {
		k := []string{a.SystemKey(), b.SystemKey()}
		slices.Sort(k)
		return a.Task + " " + strings.Join(k, " ")
	}
	// Judged on /compare long ago, with the second attempts of two systems.
	bases := server.BaseModelsOf(roundModels)
	x := runs[0].Meta
	y := runs[slices.IndexFunc(runs, func(b runstore.RunBundle) bool { return bases[b.Meta.Model] != bases[x.Model] })].Meta
	again := func(m runstore.RunMeta) string {
		return seedSuiteRun(t, st, m.Task, "2.0", m.Model, nil, nil, runstore.EvalReport{Passed: true})
	}
	if err := st.AppendVote(runstore.VoteRecord{ID: "x", SuiteVersion: "2.0", Task: x.Task, Segment: "seg_0", RunA: again(x), RunB: again(y), Outcome: "tie", Voter: "v1"}); err != nil {
		t.Fatal(err)
	}
	judged := map[string]bool{name(x, y): true}
	for _, kind := range []string{"daily", "free", "free", "free", "free"} {
		for _, r := range playRound(t, ts, "kind="+kind, "v1") {
			n := name(r.RevealA.Meta, r.RevealB.Meta)
			if judged[n] {
				t.Fatalf("%s came back in a %s round", n, kind)
			}
			judged[n] = true
		}
	}
	if len(judged) < 45 {
		t.Errorf("only %d matchups", len(judged))
	}
}

func TestOthersAreShownOnlyWhenThereAreEnough(t *testing.T) {
	_, ts := roundServer(t)
	server.RoundsAt(t, time.Date(2027, 3, 4, 12, 0, 0, 0, time.UTC))
	// Everybody prefers the film that is first by name.
	judge := func(voter string) map[string]map[string]int {
		out := map[string]map[string]int{}
		for _, p := range getRound(t, ts, "kind=daily&voter="+voter).Pairs {
			// The film's own text says which one it is; only this test can read it.
			_, _, a := call(t, "GET", ts.URL+p.SideA.VideoURL, nil)
			_, _, b := call(t, "GET", ts.URL+strings.Replace(p.SideA.VideoURL, "/a?", "/b?", 1), nil)
			outcome := "A"
			if string(b) < string(a) {
				outcome = "B"
			}
			r := castVote(t, ts, map[string]any{"pair_id": p.PairID, "outcome": outcome, "voter": voter})
			mine, theirs := r.Others["a"], r.Others["b"]
			if outcome == "B" {
				mine, theirs = theirs, mine
			}
			out[r.films()] = map[string]int{"people": r.Others["people"], "mine": mine, "theirs": theirs, "fields": len(r.Others)}
		}
		return out
	}
	for i := range 10 {
		for _, got := range judge(fmt.Sprintf("p%d", i)) {
			if want := map[string]int{"people": i, "mine": 0, "theirs": 0, "fields": 1}; !maps.Equal(got, want) {
				t.Fatalf("after %d people: %v", i, got)
			}
		}
	}
	for _, got := range judge("last") {
		if want := map[string]int{"people": 10, "mine": 10, "theirs": 0, "fields": 2}; !maps.Equal(got, want) {
			t.Fatalf("after ten people: %v", got)
		}
	}
}

// "Both are bad" is no "about the same", votes without a voter ID are from nobody knows how many
// people, and a visitor who sends the ID of a signed-in voter is somebody else.
func TestOthersCountsPeopleAndTheirAnswers(t *testing.T) {
	st, ts := roundServer(t)
	pair := getRound(t, ts, "voter=me").Pairs[0].PairID
	castVote(t, ts, map[string]any{"pair_id": pair, "outcome": "tie", "voter": "me", "vote_key": "k"})
	votes, err := st.ListVotes("")
	if err != nil {
		t.Fatal(err)
	}
	cast := func(voter, tier, outcome string) {
		v := votes[0]
		v.ID, v.Pair, v.Key, v.Voter, v.VoterTier, v.Outcome = voter, "", "", voter, tier, outcome
		if err := st.AppendVote(v); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 9 {
		cast(fmt.Sprintf("p%d", i), "unverified", []string{"both_bad", "tie", "A"}[i%3])
	}
	cast("me", runstore.VoterTierPublicPasskey, "B")
	cast("", "unverified", "A")
	cast("local-voter", "unverified", "A")
	got := castVote(t, ts, map[string]any{"pair_id": pair, "outcome": "tie", "voter": "me", "vote_key": "k"}).Others
	if want := map[string]int{"people": 10, "same": 3, "a": 3, "b": 1}; !maps.Equal(got, want) {
		t.Errorf("others: %v, want %v", got, want)
	}
}

func TestBaseModels(t *testing.T) {
	raw, err := os.ReadFile("../../web/tests/fixtures/base-models.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if got := server.BaseModelsOf(slices.Collect(maps.Keys(want))); !maps.Equal(got, want) {
		for m, base := range want {
			if got[m] != base {
				t.Errorf("%s belongs to %q, want %q", m, got[m], base)
			}
		}
	}
}

func TestTasteAsksWhatItDoesNotKnow(t *testing.T) {
	var games [][3]string
	for range 6 {
		games = append(games, [3]string{"a", "b", "A"}, [3]string{"b", "a", "B"})
	}
	if known, unknown := server.TasteWorth(games, "a", "b", "a", "c"); known >= unknown {
		t.Errorf("a pair that was answered 12 times is worth %.3f, a new one %.3f", known, unknown)
	}
	if low, high := server.TasteWorth([][3]string{{"a", "b", "A"}, {"c", "d", "A"}}, "b", "d", "a", "c"); low >= high {
		t.Errorf("the two worse ones are worth %.3f, the two better ones %.3f", low, high)
	}
}
