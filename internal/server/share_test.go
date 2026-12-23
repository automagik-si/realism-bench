package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/jpeg"
	"image/png"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
	"github.com/automagik-si/realism-bench/v2/web"
)

const shareOrigin = "https://realism.automagik.si"

// sharePage asks for a page as a link preview service does, with a false Host header.
func sharePage(t *testing.T, st *runstore.Store, public bool, path string) (int, string) {
	t.Helper()
	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, WebFS: wfs, ValidRunsOnly: public})
	defer srv.Close()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

var (
	metaTag  = regexp.MustCompile(`<meta (?:name|property)="([^"]+)" content="([^"]*)"`)
	titleTag = regexp.MustCompile(`<title>([^<]*)</title>`)
	canonTag = regexp.MustCompile(`<link rel="canonical" href="([^"]*)"`)
)

// shareTags reads the tags as a service does. A tag that appears twice is an error.
func shareTags(t *testing.T, page string) map[string]string {
	t.Helper()
	head, _, _ := strings.Cut(page, "</head>")
	tags := map[string]string{}
	add := func(key, value string) {
		if _, twice := tags[key]; twice && key != "theme-color" {
			t.Errorf("%s appears twice", key)
		}
		tags[key] = html.UnescapeString(value)
	}
	for _, m := range metaTag.FindAllStringSubmatch(head, -1) {
		add(m[1], m[2])
	}
	for _, m := range titleTag.FindAllStringSubmatch(head, -1) {
		add("title", m[1])
	}
	for _, m := range canonTag.FindAllStringSubmatch(head, -1) {
		add("canonical", m[1])
	}
	return tags
}

func saveFrame(t *testing.T, st *runstore.Store, id string, width, height int) {
	t.Helper()
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(b.Dir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "screenshots", "cp_1.png"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	b.Eval.Screenshots = []string{"screenshots/cp_1.png"}
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
}

func TestSharedRunShowsItsOwnFrameAndText(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	saveFrame(t, st, id, 1920, 1080)
	_, page := sharePage(t, st, true, "/runs/"+id+"?vote_cutoff=x")
	tags := shareTags(t, page)
	picture := shareOrigin + "/media/" + id + "/screenshots/cp_1.png?w=1280&share=1"
	title := v23OpenAI[strings.LastIndex(v23OpenAI, "/")+1:] + " · Wet parking lot · Realism Mark"
	for key, want := range map[string]string{
		"title":             title,
		"og:title":          title,
		"canonical":         shareOrigin + "/runs/" + id,
		"og:url":            shareOrigin + "/runs/" + id,
		"og:image":          picture,
		"og:image:type":     "image/jpeg",
		"og:image:width":    "1280",
		"og:image:height":   "720",
		"og:image:alt":      "A car in a parking lot on a rainy night, drawn by code that an AI model wrote.",
		"twitter:image:alt": "A car in a parking lot on a rainy night, drawn by code that an AI model wrote.",
		"twitter:card":      "summary_large_image",
		"description":       tags["og:description"],
		"og:site_name":      "Realism Mark",
	} {
		if tags[key] != want {
			t.Errorf("%s = %q, want %q", key, tags[key], want)
		}
	}
	if strings.Contains(page, "evil.example") {
		t.Error("the page repeats the Host header")
	}
	if !strings.Contains(page, `<div id="root">`) || !strings.Contains(page, "application/ld+json") {
		t.Error("the rest of the page is gone")
	}

	// The address in the tags answers with the picture that they promise.
	code, body := v23Get(t, st, true, strings.TrimPrefix(tags["og:image"], shareOrigin))
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if code != http.StatusOK || err != nil || cfg.Width != 1280 || cfg.Height != 720 {
		t.Errorf("picture: %d, %dx%d, %v", code, cfg.Width, cfg.Height, err)
	}

	// The home page has the same kinds of tags, so none is left over from it or missing.
	_, home := sharePage(t, st, true, "/")
	var a, b []string
	for key := range tags {
		a = append(a, key)
	}
	for key := range shareTags(t, home) {
		b = append(b, key)
	}
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		t.Errorf("tags of a run: %v\ntags of the home page: %v", a, b)
	}
}

// The score in the text is the one that the run page shows, and it is there only if that one is.
func TestSharedScoreIsTheScoreOfTheAPI(t *testing.T) {
	st := seedV23Store(t)
	seedPanelReports(t, st)
	// One seat of the panel is missing for this run, and this report is not valid in v2.2.
	partial, err := st.Load(v23RunID(v23Neutral, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(partial.Judges[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial.Dir, "judges.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	partial.Judge.JudgeModel = partial.Meta.Model
	if raw, err = json.Marshal(partial.Judge); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial.Dir, "judge.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// The API rounds this to 72.5, and the page rounds that to 73.
	b, err := st.Load(v23RunID(v23OpenAI, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	b.Judge.Overall = 72.46
	if err := st.SaveJudge(b.Dir, *b.Judge); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	runs, err := st.List("")
	if err != nil {
		t.Fatal(err)
	}
	with, without := map[string]int{}, map[string]int{}
	for _, b := range runs {
		for version, by := range map[string]string{"v2.2": "an AI judge", "v2.3": "AI judges"} {
			_, text, _, ok := srv.RunShareText(b, version)
			if ok != b.Eval.Passed {
				t.Errorf("%s %s: own tags %v, passed %v", version, b.Meta.ID, ok, b.Eval.Passed)
			}
			if !ok {
				continue
			}
			var detail struct {
				Score struct {
					JudgeScore *float64 `json:"judge_score"`
					JudgePanel string   `json:"judge_panel"`
				} `json:"score"`
			}
			_, body := v23Get(t, st, false, "/api/v1/runs/"+b.Meta.ID+"?scoring="+version)
			if err := json.Unmarshal(body, &detail); err != nil {
				t.Fatal(err)
			}
			want := "A film drawn only by code that an AI model wrote."
			if js := detail.Score.JudgeScore; js != nil {
				want += fmt.Sprintf(" Picture score by %s: %.0f of 100. Provisional, scoring %s.", by, math.Round(*js), version)
				with[version]++
			} else {
				without[version]++
			}
			if text != want {
				t.Errorf("%s %s:\n got %q\nwant %q", version, b.Meta.ID, text, want)
			}
		}
	}
	for _, version := range []string{"v2.2", "v2.3"} {
		if with[version] == 0 || without[version] == 0 {
			t.Errorf("%s: %d runs with a score, %d without; the test needs both", version, with[version], without[version])
		}
	}
}

// Nobody can learn from a preview, or from the page itself, that a hidden run exists.
func TestSharedLinkToAHiddenRunSaysNothing(t *testing.T) {
	st := seedV23Store(t)
	failed := v23RunID(v23Google, "r-rain-window")
	pending := v23RunID(v23OpenAI, "last-call")
	b, err := st.Load(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.Dir, "eval.json")); err != nil {
		t.Fatal(err)
	}
	untouched := v23RunID(v23OpenAI, "dusk-regatta")
	if b, err = st.Load(untouched); err != nil {
		t.Fatal(err)
	}
	b.Eval.StarterUnmodified = true
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	suite1 := seedRun(t, st, "r-wet-lot", "demo", "codex", "example-model", 60, 50).Meta.ID
	shown := v23RunID(v23OpenAI, "r-wet-lot")
	// A published failure has a page, but no film and no score that a preview could show.
	failure := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "last-call", "model_failure"))

	_, home := sharePage(t, st, true, "/")
	for _, path := range []string{
		failed, failure, pending, untouched, suite1, "r-wet-lot/unknown", "r-wet-lot", "", "x", "..%2f..%2fetc", "%00", "r-wet-lot%5cx",
		shown[:len(shown)-2], shown + "x", shown + "/screenshots/cp_1.png",
	} {
		code, page := sharePage(t, st, true, "/runs/"+path)
		if code != http.StatusOK || page != home {
			t.Errorf("/runs/%s: %d, and the page differs from the general one: %v", path, code, page != home)
		}
	}
	if _, page := sharePage(t, st, true, "/runs/"+shown); page == home {
		t.Error("a published run has no tags of its own")
	}
	if _, page := sharePage(t, st, false, "/runs/"+shown); page != home {
		t.Error("a local server names the public site for its own runs")
	}
}

func TestSharedNamesCannotBreakThePage(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		`"><script>alert(1)<`:          `"><script>alert(1)<`,
		`a' onload='x' & <!-- b -->`:   `a' onload='x' & <!-- b -->`,
		`<!-- page tags -->{{.URL}}`:   `<!-- page tags -->{{.URL}}`,
		"line\nbreak\t\u202etxt\u0000": "line break txt",
		strings.Repeat("Ü", 200):       strings.Repeat("Ü", 79) + "…",
		"url=javascript:alert(1)":      "url=javascript:alert(1)",
		"\u0000\u202e\u200b":           "", // nothing is left of it
	} {
		b.Meta.Model = name
		raw, err := json.Marshal(b.Meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(b.Dir, "meta.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		_, page := sharePage(t, st, true, "/runs/"+runstore.PublicRunID(b.Meta))
		tags := shareTags(t, page)
		title := "Wet parking lot · Realism Mark"
		if want != "" {
			title = want + " · " + title
		}
		if tags["og:title"] != title || tags["title"] != title {
			t.Errorf("%q: title %q, og:title %q", name, tags["title"], tags["og:title"])
		}
		if strings.Contains(page, "<script>alert") || strings.Count(page, "<script") != 2 {
			t.Errorf("%q: the name became part of the page", name)
		}
	}
}

func TestSharedPagesWithoutARun(t *testing.T) {
	st := seedV23Store(t)
	app, err := os.ReadFile("../../web/src/App.tsx")
	if err != nil {
		t.Fatal(err)
	}
	for path, own := range map[string]string{
		"/": "/", "/compare": "/compare", "/arena": "/compare", "/rate": "/rate", "/eval": "/rate", "/reality/": "/rate",
		"/about": "/about", "/about/": "/about", "/methodology": "/about", "/anything": "/",
	} {
		_, page := sharePage(t, st, true, path)
		tags := shareTags(t, page)
		if tags["og:url"] != shareOrigin+own || tags["canonical"] != tags["og:url"] {
			t.Errorf("%s: og:url %q, canonical %q", path, tags["og:url"], tags["canonical"])
		}
		if tags["title"] != tags["og:title"] || !strings.Contains(string(app), `"`+tags["title"]+`"`) {
			t.Errorf("%s: the browser shows another title than %q", path, tags["title"])
		}
		if regexp.MustCompile(`\d`).MatchString(tags["og:description"]) {
			t.Errorf("%s: a number in %q", path, tags["og:description"])
		}
		code, raw := webFile(t, strings.TrimPrefix(tags["og:image"], shareOrigin+"/"))
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
		if !code || err != nil || fmt.Sprint(cfg.Width, cfg.Height) != tags["og:image:width"]+" "+tags["og:image:height"] {
			t.Errorf("%s: picture %q is %dx%d, %v", path, tags["og:image"], cfg.Width, cfg.Height, err)
		}
		if len(raw) >= 300_000 {
			t.Errorf("the picture has %d bytes; some guides give WhatsApp's limit as 300 KB", len(raw))
		}
	}
}

func webFile(t *testing.T, name string) (bool, []byte) {
	t.Helper()
	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fs.ReadFile(wfs, name)
	return err == nil, raw
}

func TestShareScenesHaveTheNamesOfTheSite(t *testing.T) {
	scenes, err := os.ReadFile("../../web/src/scenes.ts")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, m := range regexp.MustCompile(`id: "([^"]+)", name: "([^"]+)"`).FindAllStringSubmatch(string(scenes), -1) {
		names[m[1]] = m[2]
	}
	st := seedV23Store(t)
	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	for _, scene := range canonicalV2Scenes {
		b, err := st.Load(v23RunID(v23OpenAI, scene))
		if err != nil {
			t.Fatal(err)
		}
		if title, _, _, ok := srv.RunShareText(b, "v2.2"); !ok || names[scene] == "" || !strings.HasSuffix(title, " · "+names[scene]+" · Realism Mark") {
			t.Errorf("%s: %q, and the site says %q", scene, title, names[scene])
		}
	}
}

// Without a frame that can be made small, the preview has no picture: not a heavy one, and not one
// that other models made.
func TestSharedRunWithoutAUsableFrame(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	for name, size := range map[string][2]int{"no frame": {0, 0}, "a small frame": {1280, 720}, "a huge frame": {4000, 2250}} {
		if size[0] > 0 {
			saveFrame(t, st, id, size[0], size[1])
		}
		_, page := sharePage(t, st, true, "/runs/"+id)
		tags := shareTags(t, page)
		for key := range tags {
			if strings.Contains(key, "image") {
				t.Errorf("%s: %s = %q", name, key, tags[key])
			}
		}
		if tags["twitter:card"] != "summary" {
			t.Errorf("%s: twitter:card %q", name, tags["twitter:card"])
		}
		if tags["og:url"] != shareOrigin+"/runs/"+id {
			t.Errorf("%s: og:url %q", name, tags["og:url"])
		}
	}
}

func TestAPageWithoutTheMarksIsSentUnchanged(t *testing.T) {
	st := seedV23Store(t)
	for _, page := range []string{"<html>no marks</html>", "<!-- page tags --> only the first", "<!-- /page tags --><!-- page tags -->"} {
		srv := server.New(server.Options{Store: st, ValidRunsOnly: true, WebFS: fstest.MapFS{"index.html": {Data: []byte(page)}}})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/about", nil))
		srv.Close()
		if rec.Body.String() != page {
			t.Errorf("%q became %q", page, rec.Body.String())
		}
	}
}

// The preview of a run that another model did, or helped with, names no model and gives no score.
func TestSharedMixedRunIsNoResultOfItsModel(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	saveFrame(t, st, id, 1920, 1080)
	load := func(served map[string]int64) runstore.RunBundle {
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.Usage.ModelsServed = served
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		return b
	}
	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	const mixed = "A film drawn only by code that AI wrote. The log does not show that the model this run is named after did all of the work"
	check := func(name string, b runstore.RunBundle, version string, isMixed bool) {
		t.Helper()
		title, text, alt, ok := srv.RunShareText(b, version)
		want := mixed + "."
		if version == "v2.3" {
			want = mixed + ", so the run gets no rank."
		}
		if !ok || (text == want) != isMixed || (title == "Wet parking lot · Realism Mark") != isMixed {
			t.Errorf("%s, %s: %q, %q, %v; mixed should be %v", name, version, title, text, ok, isMixed)
		}
		if isMixed && (strings.Contains(title+text, "gpt") || strings.Contains(text, "of 100")) {
			t.Errorf("%s, %s names the model or gives a score: %q, %q", name, version, title, text)
		}
		author := "an AI model"
		if isMixed {
			author = "AI" // it can be more than one
		}
		if want := "A car in a parking lot on a rainy night, drawn by code that " + author + " wrote."; alt != want {
			t.Errorf("%s, %s: the picture is %q, want %q", name, version, alt, want)
		}
	}
	own := v23OpenAI
	for name, tc := range map[string]struct {
		served map[string]int64
		mixed  bool
	}{
		"not recorded": {nil, false}, "own": {map[string]int64{own: 3000}, false},
		"own and no name":         {map[string]int64{own: 2000, "unknown": 1000}, false},
		"another":                 {map[string]int64{"gpt-6-luna": 3000}, true},
		"several":                 {map[string]int64{own: 2999, "gpt-6-luna": 1}, true},
		"hidden":                  {map[string]int64{"hidden-openai": 3000}, true},
		"hidden, another company": {map[string]int64{own: 2000, "hidden-anthropic": 1000}, true},
		"hidden, no company":      {map[string]int64{"hidden-name": 10, "unknown": 2990}, true},
	} {
		b := load(tc.served)
		check(name, b, "v2.2", tc.mixed)
		check(name, b, "v2.3", tc.mixed)
	}

	b := load(map[string]int64{"deepseek-v4": 3000})
	check("not declared", b, "v2.3", true)
	b.Meta.ProducingRoute = "vllm/deepseek-v4" // a name that the run declares is its own model
	check("declared", b, "v2.2", false)
	check("declared", b, "v2.3", false)

	// v2.3 learns from a correction what ran, as the run page does. v2.2 has no corrections.
	b = load(nil)
	line := fmt.Sprintf(`{"run_id":%q,"date":"2026-12-21","source":"session logs","reason":"subagents","usage":{"input_tokens":1000,"output_tokens":2000,"total_tokens":3000,"models_served":{"gpt-6-luna":3000}}}`, id)
	records := filepath.Join(st.Root, "corrections.jsonl")
	if err := os.WriteFile(records, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("corrected", b, "v2.2", false)
	check("corrected", b, "v2.3", true)
	if err := os.WriteFile(records, []byte("{\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := srv.RunShareText(b, "v2.3"); ok {
		t.Error("a run has tags of its own although its corrections cannot be read")
	}
}

// A run that did not pass has no tags of its own, whoever asks.
func TestOnlyAPassedRunHasShareText(t *testing.T) {
	st := seedV23Store(t)
	b, err := st.Load(v23RunID(v23OpenAI, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	passed := *b.Eval
	for name, change := range map[string]func(){
		"passed":        func() {},
		"failed":        func() { b.Eval.Passed = false },
		"starter files": func() { b.Eval.StarterUnmodified = true },
		"not checked":   func() { b.Eval = nil },
	} {
		eval := passed
		b.Eval = &eval
		change()
		if _, _, _, ok := srv.RunShareText(b, "v2.2"); ok != (name == "passed") {
			t.Errorf("%s: tags of its own = %v", name, ok)
		}
	}
}

// Caches between the server and a reader must not keep an old score, or the picture of a withdrawn
// run. Everything else is cached as before.
func TestCachingOfPagesAndSharedPictures(t *testing.T) {
	st := seedV23Store(t)
	shown, hidden, small := v23RunID(v23OpenAI, "r-wet-lot"), v23RunID(v23Google, "r-rain-window"), v23RunID(v23OpenAI, "last-call")
	saveFrame(t, st, shown, 1920, 1080)
	saveFrame(t, st, hidden, 1920, 1080)
	saveFrame(t, st, small, 640, 360)
	b, err := st.Load(shown)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "clip.mp4"), []byte("film"), 0o644); err != nil {
		t.Fatal(err)
	}
	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	script, err := fs.Glob(wfs, "assets/*.js")
	if err != nil || len(script) == 0 {
		t.Fatal(script, err)
	}
	srv := server.New(server.Options{Store: st, WebFS: wfs, ValidRunsOnly: true})
	defer srv.Close()
	const (
		page    = "no-cache"
		picture = "public, max-age=3600"
		frame   = "/screenshots/cp_1.png"
		share   = "?w=1280&share=1"
	)
	for _, tc := range []struct {
		path  string
		code  int
		cache string
	}{
		{"/", 200, page}, {"/about", 200, page}, {"/runs/" + shown, 200, page}, {"/runs/" + hidden, 200, page}, {"/runs/none", 200, page},
		{"/" + script[0], 200, ""}, {"/assets/share/home-1.jpg", 200, ""},
		{"/media/" + shown + frame + share, 200, picture},
		{"/media/" + small + frame + share, 200, picture}, // the stored file: it is small already
		{"/media/" + hidden + frame + share, 404, picture},
		{"/media/r-wet-lot/none" + frame + share, 404, picture},
		{"/media/" + shown + "/screenshots/cp_9.png" + share, 404, picture},
		{"/media/" + shown + frame, 200, ""}, {"/media/" + shown + frame + "?w=1280", 200, ""}, {"/media/" + hidden + frame + "?w=1280", 404, ""},
		{"/media/" + shown + "/clip.mp4" + share, 200, ""}, {"/media/" + hidden + "/clip.mp4" + share, 404, ""},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if got := rec.Header().Get("Cache-Control"); rec.Code != tc.code || got != tc.cache {
			t.Errorf("%s: %d, Cache-Control %q, want %d, %q", tc.path, rec.Code, got, tc.code, tc.cache)
		}
	}
}
