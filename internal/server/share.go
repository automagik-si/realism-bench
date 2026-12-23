package server

import (
	"bytes"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"path"
	"strings"
	"unicode"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// X, WhatsApp, Discord and LinkedIn read the HTML of a shared link and run no JavaScript, so the
// server puts the tags of the page into index.html. docs/rfc-share-previews.md has the rules.

// publicOrigin starts every absolute link. The Host header is whatever the visitor sends.
const publicOrigin = "https://realism.automagik.si"

// These two comments in web/index.html surround the tags of the home page.
const (
	tagsStart = "<!-- page tags -->"
	tagsEnd   = "<!-- /page tags -->"
)

type pageTags struct {
	Title, Description, URL string
	Picture                 sharePicture
}

type sharePicture struct {
	URL, Alt      string
	Width, Height int
}

// generalPicture stands for every page without a picture of its own, the home page included.
var generalPicture = sharePicture{
	URL:   publicOrigin + "/assets/share/home-1.jpg",
	Alt:   "The same moment of a rainy parking lot at night, drawn four times by code that four AI models wrote.",
	Width: 1200, Height: 630,
}

// The titles are those that web/src/App.tsx sets in the browser.
var fixedPages = map[string]pageTags{
	"/vote": {
		Title:       "Which film looks more real? · Realism Mark",
		Description: "Two films, one touch. Ten quick pairs show which AI model suits your eye.",
	},
	"/choose": {
		Title:       "Choose a model · Realism Mark",
		Description: "Your own votes, your budget and your computer: which AI model fits, and how sure that is.",
	},
	"/compare": {
		Title:       "Compare two films · Realism Mark",
		Description: "Watch two films of the same scene without knowing who made them, and choose the more realistic one.",
	},
	"/rate": {
		Title:       "Rate a film · Realism Mark",
		Description: "Watch one film without knowing who made it, and say how real it looks.",
	},
	"/about": {
		Title:       "How it works · Realism Mark",
		Description: "AI models write programs that draw five film scenes. This page explains how each result is checked and scored, and what the scores cannot tell you.",
	},
}

// Older addresses that open the same pages.
var pageAliases = map[string]string{
	"/arena": "/compare", "/eval": "/rate", "/reality": "/rate", "/methodology": "/about",
}

// shareScenes has the names from web/src/scenes.ts, and what each scene shows.
var shareScenes = map[string]struct{ name, shows string }{
	"r-wet-lot":       {"Wet parking lot", "A car in a parking lot on a rainy night"},
	"r-glass-counter": {"Whiskey glass", "A glass of whiskey and a mug on a steel counter"},
	"r-rain-window":   {"Rainy window", "A diner window in the rain at night"},
	"dusk-regatta":    {"Sunset sailboat", "A sailboat at sea at sunset"},
	"last-call":       {"Midnight diner", "A diner on a rainy night"},
}

var tagsTemplate = template.Must(template.New("tags").Parse(`
    <title>{{.Title}}</title>
    <meta name="description" content="{{.Description}}" />
    <link rel="canonical" href="{{.URL}}" />
    <meta property="og:title" content="{{.Title}}" />
    <meta property="og:description" content="{{.Description}}" />
    <meta property="og:type" content="website" />
    <meta property="og:url" content="{{.URL}}" />
    <meta property="og:site_name" content="Realism Mark" />
    {{- if .Picture.URL}}
    <meta property="og:image" content="{{.Picture.URL}}" />
    <meta property="og:image:type" content="image/jpeg" />
    <meta property="og:image:width" content="{{.Picture.Width}}" />
    <meta property="og:image:height" content="{{.Picture.Height}}" />
    <meta property="og:image:alt" content="{{.Picture.Alt}}" />
    <meta name="twitter:card" content="summary_large_image" />
    <meta name="twitter:image:alt" content="{{.Picture.Alt}}" />
    {{- else}}
    <meta name="twitter:card" content="summary" />
    {{- end}}
    `))

// withPageTags returns index.html with the tags of the page that r asks for. It returns the file
// unchanged for the home page, for a run that nobody may see, and for a local "view" server.
func (s *Server) withPageTags(index []byte, r *http.Request) []byte {
	if !s.opts.ValidRunsOnly {
		return index
	}
	before, rest, ok := bytes.Cut(index, []byte(tagsStart))
	_, after, ended := bytes.Cut(rest, []byte(tagsEnd))
	if !ok || !ended {
		return index
	}
	tags, ok := s.tagsFor(r)
	if !ok {
		return index
	}
	var out bytes.Buffer
	out.Write(before)
	out.WriteString(tagsStart)
	if err := tagsTemplate.Execute(&out, tags); err != nil {
		return index
	}
	out.WriteString(tagsEnd)
	out.Write(after)
	return out.Bytes()
}

func (s *Server) tagsFor(r *http.Request) (pageTags, bool) {
	p := strings.TrimRight(r.URL.Path, "/")
	if to, ok := pageAliases[p]; ok {
		p = to
	}
	if tags, ok := fixedPages[p]; ok {
		tags.URL, tags.Picture = publicOrigin+p, generalPicture
		return tags, true
	}
	if id, ok := strings.CutPrefix(p, "/runs/"); ok {
		if b, ok := s.runAt(id); ok {
			return s.runTags(r, b, defaultScoringVersion)
		}
	}
	return pageTags{}, false
}

// runTags describes one attempt at one scene. The judges' score is the only number in it: the
// others depend on votes or on other runs, and a preview is kept for a long time.
func (s *Server) runTags(r *http.Request, b runstore.RunBundle, version string) (pageTags, bool) {
	scene, ok := shareScenes[b.Meta.Task]
	if !ok || !hasPassed(b) || effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
		return pageTags{}, false
	}
	if version == scoringVersionV23 {
		// As on the run page. With a broken record the page has no score either.
		cs, err := loadCorrections(func(err error) { logStoreError(r, err) }, s.opts.Store, []runstore.RunBundle{b})
		if err != nil {
			return pageTags{}, false
		}
		cs.correct(&b)
	}
	mixed, author := mixedModels(b.Meta), "an AI model"
	if mixed {
		author = "AI"
	}
	id := runstore.PublicRunID(b.Meta)
	tags := pageTags{
		Title:   scene.name + " · Realism Mark",
		URL:     publicOrigin + "/runs/" + escapePath(id),
		Picture: s.runPicture(b, id, scene.shows+", drawn by code that "+author+" wrote."),
	}
	text := "A film drawn only by code that " + author + " wrote."
	if mixed {
		// Not shown to be a result of the model that the run is named after: no name and no score.
		tags.Description = text + " The log does not show that the model this run is named after did all of the work"
		if version == scoringVersionV23 {
			tags.Description += ", so the run gets no rank"
		}
		tags.Description += "."
		return tags, true
	}
	if v := judgeVerdictFor(version, &b); v.valid {
		// The page also says "AI judges" when there is a panel or more than one judge.
		by := "an AI judge"
		if v.panel != "" || len(v.models) > 1 {
			by = "AI judges"
		}
		// Rounded as the API and then the page round it.
		score := math.Round(math.Round(v.score*10) / 10)
		text += fmt.Sprintf(" Picture score by %s: %.0f of 100. Provisional, scoring %s.", by, score, version)
	}
	if name := shortName(path.Base(b.Meta.PublicModel())); name != "" {
		tags.Title = name + " · " + tags.Title
	}
	tags.Description = text
	return tags, true
}

// runPicture is the frame that the list shows. It is empty if the run has no frame that can be made
// small: some services refuse files as large as the stored ones, and the general picture would show
// the work of other models under the name of this one.
func (s *Server) runPicture(b runstore.RunBundle, id, alt string) sharePicture {
	rel := s.pickRunScreenshot(b)
	dir, err := s.relRunDir(b.Dir)
	if rel == "" || err != nil {
		return sharePicture{}
	}
	f, err := openMediaNoFollow(s.opts.Store.RunsDir(), dir, rel)
	if err != nil {
		return sharePicture{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return sharePicture{}
	}
	height, err := smallFrameHeight(f, st.Size(), 1280)
	if err != nil {
		return sharePicture{}
	}
	return sharePicture{
		URL:   publicOrigin + "/media/" + escapePath(id+"/"+rel) + "?w=1280&share=1",
		Alt:   alt,
		Width: 1280, Height: height,
	}
}

// shortName makes a submitted name fit for one line: no control or invisible characters, and at
// most 80 letters.
func shortName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, name)
	letters := []rune(strings.Join(strings.Fields(name), " "))
	if len(letters) > 80 {
		letters = append(letters[:79], '…')
	}
	return string(letters)
}
