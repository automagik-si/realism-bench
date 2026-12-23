package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const lightTask = "r-glass-counter" // one segment of ten seconds

var lightSize = int(runstore.LightClipBytes(10))

// lightFile is a structurally complete MP4 of the size that a light clip must have.
func lightFile(name string, size int) string {
	return fakeMP4(name + strings.Repeat(".", size-len(fakeMP4(name))))
}

// seedBlindRun is a run with one full segment, whose bytes name the model.
func seedBlindRun(t *testing.T, st *runstore.Store, model string) runstore.RunBundle {
	t.Helper()
	b := seedRun(t, st, lightTask, "demo", "codex", model, 60, 90)
	writeFile(t, filepath.Join(b.Dir, "segments", "seg_0.mp4"), "FULL "+model)
	b.Eval.SegmentVideos = []string{"segments/seg_0.mp4"}
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	return b
}

func seedTake(t *testing.T, st *runstore.Store, light string) string {
	t.Helper()
	dir := filepath.Join(st.RealTakesDir(), "take-1")
	if err := os.MkdirAll(filepath.Join(dir, "light"), 0o755); err != nil {
		t.Fatal(err)
	}
	take, _ := json.Marshal(runstore.RealTake{ID: "take-1", SuiteVersion: "1.0", Task: lightTask, Segment: "seg_0", VideoFile: "take.mp4", CameraInfo: "Sony"})
	writeFile(t, filepath.Join(dir, "take.json"), string(take))
	writeFile(t, filepath.Join(dir, "take.mp4"), "FULL take")
	if light != "" {
		writeFile(t, filepath.Join(dir, "light", "take.mp4"), light)
	}
	return dir
}

func putLight(t *testing.T, ts *httptest.Server, b runstore.RunBundle, body string) {
	t.Helper()
	if code, reply := postRunFileReply(t, ts, b.Meta.ID, "kind=light&name=seg_0.mp4", "tok", strings.NewReader(body)); code != http.StatusOK {
		t.Fatalf("light clip of %s: got %d %s", b.Meta.Model, code, reply)
	}
}

type pairReply struct {
	Available bool   `json:"available"`
	AllDone   bool   `json:"all_done"`
	PairID    string `json:"pair_id"`
	Light     *bool  `json:"light"`
	SideA     struct {
		VideoURL string `json:"video_url"`
	} `json:"side_a"`
	SideB struct {
		VideoURL string `json:"video_url"`
	} `json:"side_b"`
}

func getBody(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// A pair is light on both sides or on none, whatever is missing, and stays so until the vote.
func TestPairNeverMixesLightAndFull(t *testing.T) {
	st, ts := webCopyServer(t)
	a, b := seedBlindRun(t, st, "model-a"), seedBlindRun(t, st, "model-b")
	lightA, lightB := lightFile("LIGHT a", lightSize), lightFile("LIGHT b", lightSize)
	take := ""

	check := func(name string, light bool) pairReply {
		t.Helper()
		var p pairReply
		for range 12 { // sides and pairs are drawn at random
			getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v", &p)
			if !p.Available || p.Light == nil || *p.Light != light {
				t.Fatalf("%s: got %+v, want light=%v", name, p, light)
			}
			ra, bodyA := getBody(t, ts.URL+p.SideA.VideoURL)
			rb, bodyB := getBody(t, ts.URL+p.SideB.VideoURL)
			for _, body := range []string{bodyA, bodyB} {
				if strings.Contains(body, "LIGHT") != light || strings.Contains(body, "FULL") == light {
					t.Fatalf("%s: a side has %.20q, want light=%v", name, body, light)
				}
			}
			if light {
				// Apart from the picture nothing may differ between the two sides.
				ra.Header.Del("Date")
				rb.Header.Del("Date")
				if ha, hb := headerText(ra), headerText(rb); ha != hb {
					t.Fatalf("%s: the headers differ:\n%s\n%s", name, ha, hb)
				}
			}
		}
		return p
	}

	check("no light clips", false)
	putLight(t, ts, a, lightA)
	half := check("one side only", false)
	putLight(t, ts, b, lightB)
	check("both", true)
	if _, body := getBody(t, ts.URL+half.SideA.VideoURL); !strings.Contains(body, "FULL") {
		t.Fatalf("a pair changed its version after it was handed out: %.20q", body)
	}

	// A real take without a light clip: a full film would mean "probably real".
	take = seedTake(t, st, "")
	check("a take without a light clip", false)
	writeFile(t, filepath.Join(take, "light", "take.mp4"), lightFile("LIGHT take", lightSize))
	open := check("all three", true)

	// Another size is another version.
	writeFile(t, filepath.Join(a.Dir, "light", "seg_0.mp4"), lightFile("LIGHT a", lightSize-1000))
	writeFile(t, filepath.Join(b.Dir, "light", "seg_0.mp4"), lightFile("LIGHT b", lightSize-2000))
	check("sizes that differ", false)
	writeFile(t, filepath.Join(b.Dir, "light", "seg_0.mp4"), lightFile("LIGHT b", lightSize-1000))
	writeFile(t, filepath.Join(take, "light", "take.mp4"), lightFile("LIGHT take", lightSize-1000))
	check("all of one wrong size", false)
	writeFile(t, filepath.Join(a.Dir, "light", "seg_0.mp4"), lightA)
	writeFile(t, filepath.Join(b.Dir, "light", "seg_0.mp4"), lightB)
	check("only the take has a wrong size", false)
	writeFile(t, filepath.Join(take, "light", "take.mp4"), lightFile("LIGHT take", lightSize))

	// The open pair was promised light clips. If one goes away the film is an error, not the full one.
	for _, b := range []runstore.RunBundle{a, b} {
		if code := postRunFile(t, ts, b.Meta.ID, "kind=segments&name=seg_0.mp4&offset=0", "tok", strings.NewReader("FULL new")); code != http.StatusOK {
			t.Fatalf("segment upload: got %d", code)
		}
	}
	for _, u := range []string{open.SideA.VideoURL, open.SideB.VideoURL} {
		if resp, body := getBody(t, ts.URL+u); resp.StatusCode != http.StatusNotFound && !strings.Contains(body, "LIGHT take") {
			t.Fatalf("a light pair got %d %.20q", resp.StatusCode, body)
		}
	}
}

func headerText(r *http.Response) string {
	var b strings.Builder
	_ = r.Header.Write(&b)
	return b.String()
}

// One film alone must not say "real camera" by its version, and its answer must not name anyone.
func TestSingleFilmVersionSaysNothing(t *testing.T) {
	st, ts := webCopyServer(t)
	run := seedBlindRun(t, st, "model-a")
	run.Meta.SuiteVersion = "1.0"
	if err := st.SaveMeta(run.Dir, run.Meta); err != nil {
		t.Fatal(err)
	}
	putLight(t, ts, run, lightFile("LIGHT a", lightSize))
	dir := seedTake(t, st, "")
	next := func() map[string]any {
		var c map[string]any
		getJSON(t, ts.URL+"/api/v1/reality/next?voter=v", &c)
		return c
	}
	for range 12 {
		if c := next(); c["light"] != false {
			t.Fatalf("the take has no light clip, so a light film would be the AI one: %v", c)
		}
	}
	for _, off := range []int{-1, 1} {
		writeFile(t, filepath.Join(dir, "light", "take.mp4"), lightFile("LIGHT take", lightSize+off))
		for range 12 {
			if c := next(); c["light"] != false {
				t.Fatalf("the take's light clip is %d byte off, so its size would name it: %v", off, c)
			}
		}
	}
	writeFile(t, filepath.Join(dir, "light", "take.mp4"), lightFile("LIGHT take", lightSize))
	hex := regexp.MustCompile(`[0-9a-f]{24}`)
	seen := map[string]bool{}
	for range 40 {
		c := next()
		resp, body := getBody(t, ts.URL+c["video_url"].(string))
		if c["light"] != true || !strings.Contains(body, "LIGHT") {
			t.Fatalf("got %v %.20q, want light", c, body)
		}
		raw, _ := json.Marshal(c)
		resp.Header.Del("Date")
		seen[hex.ReplaceAllString(string(raw), "ID")+headerText(resp)] = true
	}
	if len(seen) != 1 {
		t.Fatalf("the answers for a real and an AI film differ: %v", seen)
	}
}

// The vote says which version was seen, so that votes on full films can be told apart.
func TestVotesRecordTheVersion(t *testing.T) {
	st, ts := webCopyServer(t)
	a, b := seedBlindRun(t, st, "model-a"), seedBlindRun(t, st, "model-b")
	post := func(url string, body map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		resp, err := http.Post(ts.URL+url, "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: got %d", url, resp.StatusCode)
		}
	}
	for i, light := range []bool{false, true} {
		if light {
			putLight(t, ts, a, lightFile("LIGHT", lightSize))
			putLight(t, ts, b, lightFile("LIGHT", lightSize))
		}
		var p pairReply
		getJSON(t, ts.URL+"/api/v1/arena/pair?allow_repeats=1&voter=v", &p)
		post("/api/v1/arena/vote", map[string]any{"pair_id": p.PairID, "outcome": "tie", "voter": "v"})
		var c map[string]any
		getJSON(t, ts.URL+"/api/v1/reality/next?allow_repeats=1&voter=v", &c)
		post("/api/v1/reality/vote", map[string]any{"challenge_id": c["challenge_id"], "realism_tier": 2, "voter": "v"})
		votes, err := st.ListVotes("")
		if err != nil || len(votes) != i+1 {
			t.Fatalf("votes: %v %v", votes, err)
		}
		ratings, err := st.ListRealityVotes("")
		if err != nil || len(ratings) != i+1 {
			t.Fatalf("ratings: %v %v", ratings, err)
		}
		count := 0
		for _, v := range votes {
			if v.Light {
				count++
			}
		}
		for _, v := range ratings {
			if v.Light {
				count++
			}
		}
		if count != 2*i {
			t.Fatalf("round %d: %d votes are marked light", i, count)
		}
	}
}

// A page that loads the next pair ahead does not get the one that is still open.
func TestNextPairSkipsTheOpenOne(t *testing.T) {
	st, ts := webCopyServer(t)
	seedBlindRun(t, st, "model-a")
	seedBlindRun(t, st, "model-b")
	matchup := func(id string) string {
		resp, err := http.Post(ts.URL+"/api/v1/arena/vote", "application/json", strings.NewReader(`{"pair_id":"`+id+`","outcome":"tie","voter":"`+id+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v struct {
			A, B struct {
				Meta struct {
					Model string `json:"model"`
				} `json:"meta"`
			}
		}
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		_ = json.Unmarshal(m["reveal_a"], &v.A)
		_ = json.Unmarshal(m["reveal_b"], &v.B)
		x, y := v.A.Meta.Model, v.B.Meta.Model
		if x == "" || y == "" {
			t.Fatalf("no reveal: %s", raw)
		}
		return min(x, y) + "+" + max(x, y)
	}
	var p, q pairReply
	getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v", &p)
	getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v&after="+p.PairID, &q)
	if q.Available || q.AllDone {
		t.Fatalf("the only pair is open and not judged, got %+v", q)
	}
	seedBlindRun(t, st, "model-c")
	for range 10 {
		getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v", &p)
		getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v&after="+p.PairID, &q)
		if a, b := matchup(p.PairID), matchup(q.PairID); a == b {
			t.Fatalf("the next pair is the open one: %s", a)
		}
	}

	var c, d struct {
		ID string `json:"challenge_id"`
	}
	film := func(id string) string {
		_, body := getBody(t, ts.URL+"/api/v1/reality/video/"+id)
		return body
	}
	for range 10 {
		getJSON(t, ts.URL+"/api/v1/reality/next?voter=v", &c)
		getJSON(t, ts.URL+"/api/v1/reality/next?voter=v&after="+c.ID, &d)
		if film(c.ID) == film(d.ID) {
			t.Fatal("the next film is the open one")
		}
	}
}

// ?after= must not become a way to find out what an open pair or film shows. It counts only for the
// voter who got the item, and only once: whoever could ask again and again, and reveal each answer
// with a vote under another name, would find the one matchup that never comes.
func TestAfterSaysNothingAboutAnOpenItem(t *testing.T) {
	for _, page := range []struct{ next, id, vote string }{
		{"/api/v1/arena/pair", "pair_id", "/api/v1/arena/vote"},
		{"/api/v1/reality/next", "challenge_id", "/api/v1/reality/vote"},
	} {
		t.Run(page.id, func(t *testing.T) {
			st, ts := webCopyServer(t)
			for _, m := range []string{"model-a", "model-b", "model-c"} { // three pairs, three films
				seedBlindRun(t, st, m)
			}
			ask := func(query string) map[string]any {
				t.Helper()
				var c map[string]any
				getJSON(t, ts.URL+page.next+"?"+query, &c)
				return c
			}
			// shows names what an item shows, by its bytes, which the test can read.
			shows := func(c map[string]any) string {
				t.Helper()
				if c["available"] != true {
					t.Fatalf("got nothing: %v", c)
				}
				if u, ok := c["video_url"].(string); ok {
					_, body := getBody(t, ts.URL+u)
					return body
				}
				_, a := getBody(t, ts.URL+c["side_a"].(map[string]any)["video_url"].(string))
				_, b := getBody(t, ts.URL+c["side_b"].(map[string]any)["video_url"].(string))
				return min(a, b) + "+" + max(a, b)
			}
			// comes reports whether the open item is still among the answers. With three of a kind
			// 60 answers without it are no accident (one in 10^10).
			comes := func(open string, query func(i int) string) bool {
				t.Helper()
				for i := range 60 {
					if shows(ask(query(i))) == open {
						return true
					}
				}
				return false
			}

			open := ask("voter=victim")
			id, film := open[page.id].(string), shows(open)
			if !comes(film, func(i int) string { return fmt.Sprintf("voter=new-%d&after=%s", i, id) }) {
				t.Error("many new voters find the open item of another one: it never comes")
			}
			if !comes(film, func(int) string { return "voter=other&after=" + id }) {
				t.Error("another voter finds the open item by asking again: it never comes")
			}
			if !comes(film, func(int) string { return "after=" + id }) {
				t.Error("without a voter ID the open item can be found: it never comes")
			}
			if shows(ask("voter=victim&after="+id)) == film {
				t.Error("the voter's own open item came again")
			}
			if !comes(film, func(int) string { return "voter=victim&after=" + id }) {
				t.Error("the voter finds the open item by asking again: it never comes")
			}

			// Somebody who has judged everything but the open item. For another voter the answer is
			// the same as without after=.
			judge := func(voter string, but string) {
				t.Helper()
				for done := map[string]bool{}; len(done) < 2; {
					c := ask("allow_repeats=1&voter=" + voter)
					if f := shows(c); f != but && !done[f] {
						done[f] = true
						raw, _ := json.Marshal(map[string]any{page.id: c[page.id], "voter": voter, "outcome": "tie", "realism_tier": 2})
						resp, err := http.Post(ts.URL+page.vote, "application/json", strings.NewReader(string(raw)))
						if err != nil || resp.StatusCode != http.StatusOK {
							t.Fatalf("vote: %v %v", resp, err)
						}
						_ = resp.Body.Close()
					}
				}
			}
			judge("oracle", film)
			ids := regexp.MustCompile(`[0-9a-f]{24}`)
			text := func(c map[string]any) string {
				raw, _ := json.Marshal(c)
				return ids.ReplaceAllString(string(raw), "ID")
			}
			if with, without := text(ask("voter=oracle&after="+id)), text(ask("voter=oracle")); with != without {
				t.Errorf("after= of another voter changes the answer:\n%s\n%s", with, without)
			}
			// For the own item: nothing to load ahead, and no claim that all is done.
			mine := ask("voter=oracle")
			last := ask("voter=oracle&after=" + mine[page.id].(string))
			if last["available"] != false || last["all_done"] != false || last["remaining"] != mine["remaining"] {
				t.Errorf("only the open item is left: got %v", last)
			}
		})
	}
}

func TestLightClipUploadRules(t *testing.T) {
	st, ts := webCopyServer(t)
	good := lightFile("LIGHT", lightSize)
	unsized := func(body string) io.Reader { return io.MultiReader(strings.NewReader(body)) }
	for _, tc := range []struct {
		name  string
		query string
		body  io.Reader
		want  int
		reply string
	}{
		{"accepted, although larger than its segment", "kind=light&name=seg_0.mp4", strings.NewReader(good), http.StatusOK, `"ok":true`},
		{"accepted without a length header", "kind=light&name=seg_0.mp4", unsized(good), http.StatusOK, `"ok":true`},
		{"one byte short", "kind=light&name=seg_0.mp4", strings.NewReader(lightFile("LIGHT", lightSize-1)), http.StatusBadRequest, "exactly"},
		{"one byte long", "kind=light&name=seg_0.mp4", strings.NewReader(lightFile("LIGHT", lightSize+1)), http.StatusRequestEntityTooLarge, "exactly"},
		{"one byte long without a length header", "kind=light&name=seg_0.mp4", unsized(lightFile("LIGHT", lightSize+1)), http.StatusRequestEntityTooLarge, "exactly"},
		{"empty", "kind=light&name=seg_0.mp4", strings.NewReader(""), http.StatusBadRequest, "empty light clip"},
		{"cut off", "kind=light&name=seg_0.mp4", strings.NewReader(good[:lightSize-9]), http.StatusBadRequest, "not a complete MP4"},
		{"in chunks", "kind=light&name=seg_0.mp4&offset=0", strings.NewReader(good), http.StatusBadRequest, "one request"},
		{"a segment that this scene does not have", "kind=light&name=seg_1.mp4", strings.NewReader(good), http.StatusBadRequest, "segment of this scene"},
		{"a name with a folder", "kind=light&name=../seg_0.mp4", strings.NewReader(good), http.StatusBadRequest, "segment of this scene"},
		{"a name with a Windows folder", "kind=light&name=x%5Cseg_0.mp4", strings.NewReader(good), http.StatusBadRequest, "segment of this scene"},
		{"no name", "kind=light", strings.NewReader(good), http.StatusBadRequest, "segment of this scene"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := seedBlindRun(t, st, "model-a")
			code, reply := postRunFileReply(t, ts, b.Meta.ID, tc.query, "tok", tc.body)
			if code != tc.want || !strings.Contains(reply, tc.reply) {
				t.Fatalf("got %d %s, want %d with %q", code, reply, tc.want, tc.reply)
			}
			entries, _ := os.ReadDir(filepath.Join(b.Dir, "light"))
			if want := map[bool]int{true: 1}[tc.want == http.StatusOK]; len(entries) != want {
				t.Fatalf("light/ holds %v, want %d file(s)", entries, want)
			}
		})
	}
	b := seedBlindRun(t, st, "model-b")
	if code := postRunFile(t, ts, b.Meta.ID, "kind=light&name=seg_0.mp4", "wrong", strings.NewReader(good)); code != http.StatusUnauthorized {
		t.Fatalf("without the submit token: got %d, want 401", code)
	}
	if err := os.Remove(filepath.Join(b.Dir, "segments", "seg_0.mp4")); err != nil {
		t.Fatal(err)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=light&name=seg_0.mp4", "tok", strings.NewReader(good)); code != http.StatusNotFound {
		t.Fatalf("without its segment: got %d, want 404", code)
	}
}

// Public bytes of a light clip could be compared with those of a blind film, which would name its
// run. So no address outside the open pair or film may serve them, whatever a report says.
func TestLightClipsHaveNoPublicAddress(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedBlindRun(t, st, "model-a")
	putLight(t, ts, b, lightFile("LIGHT", lightSize))
	b.Eval.VideoFile = "light/seg_0.mp4"
	b.Eval.SegmentVideos = []string{"light/seg_0.mp4"}
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	for _, asset := range []string{"light/seg_0.mp4", "light/", "light", "segments/../light/seg_0.mp4", "light%2fseg_0.mp4"} {
		if code, body := getMedia(t, ts, b.Meta.ID, asset); code == http.StatusOK || strings.Contains(body, "LIGHT") {
			t.Errorf("/media/…/%s is public: %d", asset, code)
		}
	}
	var c map[string]any
	getJSON(t, ts.URL+"/api/v1/reality/next?voter=v", &c)
	if c["available"] != false {
		t.Errorf("a report that names a light clip as its film was accepted: %v", c)
	}
	_, detail := getBody(t, ts.URL+"/api/v1/runs/"+b.Meta.ID)
	b.Eval.VideoFile, b.Eval.SegmentVideos = "showcase.mp4", []string{"segments/seg_0.mp4"}
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	if _, detail = getBody(t, ts.URL+"/api/v1/runs/"+b.Meta.ID); strings.Contains(detail, "light/") {
		t.Errorf("the run's own page names its light clip: %s", detail)
	}
	if code, body := getMedia(t, ts, b.Meta.ID, "segments/seg_0.mp4"); code != http.StatusOK || body != "FULL model-a" {
		t.Errorf("full segment: got %d %q", code, body)
	}
}

func TestLightClipNeverFollowsSymlinks(t *testing.T) {
	st, ts := webCopyServer(t)
	a, b := seedBlindRun(t, st, "model-a"), seedBlindRun(t, st, "model-b")
	good := lightFile("LIGHT", lightSize)
	putLight(t, ts, b, good)
	if err := os.Symlink(filepath.Join(b.Dir, "light"), filepath.Join(a.Dir, "light")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var p pairReply
	getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v", &p)
	if *p.Light {
		t.Error("a light clip behind a link counts")
	}
	if code := postRunFile(t, ts, a.Meta.ID, "kind=light&name=seg_0.mp4", "tok", strings.NewReader(good)); code != http.StatusConflict {
		t.Errorf("upload through a link: got %d, want 409", code)
	}
	if code := postRunFile(t, ts, a.Meta.ID, "kind=segments&name=seg_0.mp4&offset=0", "tok", strings.NewReader("FULL")); code != http.StatusOK {
		t.Errorf("segment upload: got %d", code)
	}
	if got := readFile(t, filepath.Join(b.Dir, "light", "seg_0.mp4")); got != good {
		t.Error("another run's light clip was changed through the link")
	}
}

// Submitting a run makes its light clips: every frame, the fixed size, and no trace of the source.
func TestSubmitUploadsLightClips(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, ts := webCopyServer(t)
	var sizes []int
	for name, look := range map[string]string{
		"noisy": "testsrc2=size=640x360:rate=30:duration=10,noise=alls=60:allf=t", // too much for the size
		"plain": "color=black:size=640x360:rate=30:duration=10",                   // far too little
	} {
		b := seedBlindRun(t, src, "model-"+name)
		segment := filepath.Join(b.Dir, "segments", "seg_0.mp4")
		if out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-f", "lavfi", "-i", look,
			"-metadata", "title=SECRET-"+name, "-c:v", "libx264", "-preset", "ultrafast", "-crf", "30", "-pix_fmt", "yuv420p",
			"-movflags", "+faststart", segment).CombinedOutput(); err != nil {
			t.Fatalf("make segment: %v %s", err, out)
		}
		res, err := client.Submit(ts.URL, "tok", b)
		if err != nil {
			t.Fatal(err)
		}
		dir, err := st.RunDir(res.RunID)
		if err != nil {
			t.Fatal(err)
		}
		clip := filepath.Join(dir, "light", "seg_0.mp4")
		body := readFile(t, clip)
		sizes = append(sizes, len(body))
		// ffmpeg signs with its name and version, such as Lavf62.3.100. The name alone can also turn up
		// by chance: the film is 2 MB of nearly random bytes, and different ones in every run.
		if trace := regexp.MustCompile(`SECRET|x264 - core|Lav[cf]\d+\.`).FindString(body); trace != "" {
			t.Errorf("%s: the clip contains %q", name, trace)
		}
		if i, j := strings.Index(body, "moov"), strings.Index(body, "mdat"); i < 0 || i > j {
			t.Errorf("%s: the index is not in front", name)
		}
		probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
			"stream=codec_type,width,height,r_frame_rate,duration,nb_frames", "-of", "csv=p=0", clip).Output()
		if err != nil || strings.TrimSpace(string(probe)) != "video,1280,720,30/1,10.000000,300" {
			t.Errorf("%s: err=%v got %q", name, err, probe)
		}
		if _, err := os.Stat(filepath.Join(b.Dir, "light")); !os.IsNotExist(err) {
			t.Errorf("%s: submit wrote light/ into the local run directory", name)
		}
	}
	if sizes[0] != lightSize || sizes[1] != lightSize {
		t.Errorf("sizes %v, want %d", sizes, lightSize)
	}
	var p pairReply
	getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v", &p)
	if p.Light == nil || !*p.Light {
		t.Errorf("two submitted runs: got %+v, want a light pair", p)
	}
}

// A run that was withdrawn takes its light clip with it.
func TestLightClipOfAWithdrawnRunIsGone(t *testing.T) {
	st, ts := webCopyServer(t)
	a, b := seedBlindRun(t, st, "model-a"), seedBlindRun(t, st, "model-b")
	putLight(t, ts, a, lightFile("LIGHT a", lightSize))
	putLight(t, ts, b, lightFile("LIGHT b", lightSize))
	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	t.Cleanup(srv.Close)
	valid := httptest.NewServer(srv.Handler())
	t.Cleanup(valid.Close)
	var p pairReply
	getJSON(t, valid.URL+"/api/v1/arena/pair?voter=v", &p)
	if p.Light == nil || !*p.Light {
		t.Fatalf("got %+v", p)
	}
	b.Eval.Passed = false
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // a new modification time
	for _, u := range []string{p.SideA.VideoURL, p.SideB.VideoURL} {
		if resp, _ := getBody(t, valid.URL+u); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", u, resp.StatusCode)
		}
	}
}

// A request that is refused before it writes anything leaves the small copies alone.
func TestRefusedUploadKeepsTheSmallCopies(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedBlindRun(t, st, "model-a")
	good := lightFile("LIGHT", lightSize)
	putLight(t, ts, b, good)
	if err := os.MkdirAll(filepath.Join(b.Dir, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(b.Dir, "web", "showcase.mp4"), "WEB")
	if err := os.Remove(filepath.Join(b.Dir, "showcase.mp4")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for query, want := range map[string]int{
		"kind=segments&name=seg_0.mp4&offset=notanumber":      http.StatusBadRequest,
		"kind=segments&name=seg_0.mp4&offset=-1":              http.StatusBadRequest,
		"kind=segments&name=seg_0.mp4&copy_from=other.mp4":    http.StatusBadRequest,
		"kind=segments&name=seg_0.mp4&copy_from=showcase.mp4": http.StatusNotFound,
		"kind=video&offset=notanumber":                        http.StatusBadRequest,
		"kind=video&copy_from=showcase.mp4":                   http.StatusBadRequest,
	} {
		if code := postRunFile(t, ts, b.Meta.ID, query, "tok", strings.NewReader("x")); code != want {
			t.Errorf("%s: got %d, want %d", query, code, want)
		}
		for file, body := range map[string]string{"light/seg_0.mp4": good, "web/showcase.mp4": "WEB"} {
			if got, err := os.ReadFile(filepath.Join(b.Dir, file)); err != nil || string(got) != body {
				t.Fatalf("%s: %s is gone: %v", query, file, err)
			}
		}
	}
}
